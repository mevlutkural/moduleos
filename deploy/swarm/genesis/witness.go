package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const WitnessVersion = "genesis-independent-witness-v1"

type WitnessConfig struct {
	Schema         string         `json:"schema"`
	GuardFile      string         `json:"guard_file"`
	AgentBase      string         `json:"agent_base"`
	AgentKeyFile   string         `json:"agent_key_file"`
	AuthKeyFile    string         `json:"auth_key_file"`
	SigningKeyFile string         `json:"signing_key_file"`
	StateDir       string         `json:"state_dir"`
	Mode           ControllerMode `json:"mode"`
}
type WitnessOperation string

const (
	WitnessChallenge     WitnessOperation = "challenge"
	WitnessStart         WitnessOperation = "start"
	WitnessArmFault      WitnessOperation = "arm"
	WitnessRelease       WitnessOperation = "release"
	WitnessAbort         WitnessOperation = "abort"
	WitnessCheckpoint    WitnessOperation = "checkpoint"
	WitnessCollectionEnd WitnessOperation = "collection_end"
	WitnessFinish        WitnessOperation = "finish"
)

type WitnessRequest struct {
	DurationNS int64            `json:"duration_ns,omitempty"`
	Schema     string           `json:"schema"`
	Run        string           `json:"run"`
	Nonce      string           `json:"nonce"`
	Operation  WitnessOperation `json:"operation"`
	Scenario   ScenarioID       `json:"scenario,omitempty"`
	Lease      string           `json:"lease,omitempty"`
	Chunk      string           `json:"chunk,omitempty"`
	First      uint64           `json:"first"`
	Last       uint64           `json:"last"`
	Tail       string           `json:"tail,omitempty"`
	Previous   string           `json:"previous,omitempty"`
}
type WitnessReceipt struct {
	DurationNS int64            `json:"duration_ns,omitempty"`
	Collector  string           `json:"collector,omitempty"`
	Schema     string           `json:"schema"`
	Run        string           `json:"run"`
	Nonce      string           `json:"nonce"`
	Operation  WitnessOperation `json:"operation"`
	Mode       ControllerMode   `json:"mode"`
	Scope      string           `json:"scope"`
	Process    string           `json:"process"`
	Sequence   uint64           `json:"sequence"`
	ElapsedNS  int64            `json:"elapsed_ns"`
	UTC        string           `json:"utc"`
	Stage      string           `json:"stage"`
	Request    string           `json:"request"`
	Previous   string           `json:"previous"`
	Chunk      string           `json:"chunk,omitempty"`
	First      uint64           `json:"first"`
	Last       uint64           `json:"last"`
	Tail       string           `json:"tail,omitempty"`
	Arm        *WitnessArm      `json:"arm,omitempty"`
	Signature  string           `json:"signature"`
}

func (r WitnessRequest) valid() bool {
	if r.DurationNS < 0 || r.DurationNS != 0 && r.Operation != WitnessCollectionEnd {
		return false
	}
	if r.Schema != WitnessVersion || !labRun.MatchString(r.Run) || !labSession.MatchString(r.Nonce) || (r.Previous != "" && !digest.MatchString(r.Previous)) {
		return false
	}
	if r.Operation == WitnessArmFault || r.Operation == WitnessRelease || r.Operation == WitnessAbort {
		return nativeScenario(r.Scenario) && digest.MatchString(r.Lease) && r.Chunk == "" && r.Tail == "" && r.First == 0 && r.Last == 0
	}
	if r.Scenario != "" || r.Lease != "" {
		return false
	}
	switch r.Operation {
	case WitnessChallenge:
		return r.Chunk == "" && r.Tail == "" && r.First == 0 && r.Last == 0
	case WitnessStart:
		return digest.MatchString(r.Chunk) && r.Tail == "" && r.First == 0 && r.Last == 0
	case WitnessCheckpoint, WitnessCollectionEnd, WitnessFinish:
		return digest.MatchString(r.Chunk) && digest.MatchString(r.Tail) && r.First > 0 && r.Last >= r.First && r.Last <= 500000
	}
	return false
}

func (r WitnessReceipt) canonical() []byte { r.Signature = ""; b, _ := json.Marshal(r); return b }
func (r WitnessReceipt) verify(pub string) bool {
	p, ok := publicKey(pub)
	s, e := base64.StdEncoding.DecodeString(r.Signature)
	_, e2 := time.Parse(time.RFC3339Nano, r.UTC)
	return ok && e == nil && e2 == nil && validWitnessWire(r) && ed25519.Verify(p, r.canonical(), s)
}

type nativeObserver interface {
	call(context.Context, NativeOperation, ScenarioID, string, *WitnessArm) (NativeReceipt, error)
	close()
}
type witnessLease struct {
	arm      WitnessArm
	deadline time.Time
}
type Witness struct {
	collector   string
	mu          sync.Mutex
	g           LabGuard
	mode        ControllerMode
	key         ed25519.PrivateKey
	auth        Credential
	agent       nativeObserver
	dir         string
	unlock      func() error
	process     string
	sequence    uint64
	previous    string
	start       time.Time
	collection  bool
	finished    bool
	failed      bool
	checkpoint  uint64
	lastEvent   uint64
	lease       *witnessLease
	requestSeen map[string]bool
}

func NewWitness(path string) (*Witness, error) {
	b, e := privateLabRead(path, 8192)
	var c WitnessConfig
	if e != nil || decodeLab(b, &c) != nil || c.Schema != WitnessVersion || (!c.Mode.Integrated()) {
		return nil, errors.New("witness_configuration_invalid")
	}
	g, e := LoadLabGuard(c.GuardFile)
	if e != nil || g.Faults == nil || !labNoSymlinkDirectory(c.StateDir, true) {
		return nil, errors.New("witness_configuration_invalid")
	}
	// Placement is checked on the actual host, not taken from an input. Only
	// the one-hour amd64 run places its witness on the target.
	if !placementAllowed(c.Mode, g) || !runningPlacement(g, WitnessUnit) {
		return nil, errors.New("witness_placement_invalid")
	}
	key, e := loadSigningKey(c.SigningKeyFile, g.Faults.WitnessPublic)
	if e != nil {
		return nil, e
	}
	auth, e := CredentialFile(c.AuthKeyFile)
	if e != nil {
		return nil, e
	}
	agentKey, e := CredentialFile(c.AgentKeyFile)
	if e != nil || agentKey.value == auth.value {
		return nil, errors.New("witness_keys_not_separate")
	}
	a, e := newNativeClient(c.AgentBase, g, agentKey)
	if e != nil {
		return nil, e
	}
	unlock, e := witnessLock(filepath.Join(c.StateDir, "witness.lock"))
	if e != nil {
		a.close()
		return nil, e
	}
	if entries, e := os.ReadDir(c.StateDir); e != nil || len(entries) != 1 {
		unlock()
		a.close()
		return nil, errors.New("witness_no_resume")
	}
	nonce, e := freshNonce()
	if e != nil {
		unlock()
		a.close()
		return nil, e
	}
	collector, e := executableProof()
	if e != nil {
		unlock()
		a.close()
		return nil, proofError()
	}
	return &Witness{g: g, mode: c.Mode, key: key, auth: auth, agent: a, dir: c.StateDir, unlock: unlock, process: hashLab([]byte(nonce)), requestSeen: map[string]bool{}, collector: collector}, nil
}
func (w *Witness) Close() error { w.agent.close(); return w.unlock() }
func (w *Witness) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("Cache-Control", "no-store")
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != "POST" || r.URL.Path != "/v1/witness" || r.URL.RawQuery != "" || media != "application/json" || len(r.Header.Values("Authorization")) != 1 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+w.auth.value)) {
		out.WriteHeader(401)
		io.WriteString(out, `{"error":"witness_request_refused"}`)
		return
	}
	r.Body = http.MaxBytesReader(out, r.Body, 8192)
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	var req WitnessRequest
	if e != nil || decodeLab(b, &req) != nil || !req.valid() || req.Run != w.g.RunID {
		out.WriteHeader(400)
		io.WriteString(out, `{"error":"witness_request_refused"}`)
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), 30*time.Second)
	defer stop()
	receipt := w.execute(ctx, req, b)
	_ = json.NewEncoder(out).Encode(receipt)
}
func (w *Witness) execute(ctx context.Context, req WitnessRequest, raw []byte) (r WitnessReceipt) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	r = WitnessReceipt{Schema: WitnessVersion, Run: w.g.RunID, Nonce: req.Nonce, Operation: req.Operation, Mode: w.mode, Scope: nativeScope(w.g), Process: w.process, Sequence: w.sequence + 1, UTC: now.UTC().Format(time.RFC3339Nano), Stage: "refused", Request: hashLab(raw), Previous: w.previous, First: req.First, Last: req.Last, Chunk: req.Chunk, Tail: req.Tail, DurationNS: req.DurationNS}
	r.Collector = w.collector
	if !w.start.IsZero() {
		r.ElapsedNS = int64(now.Sub(w.start))
	}
	defer func() { r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(w.key, r.canonical())) }()
	if !req.valid() || req.Run != w.g.RunID || w.failed || w.finished || w.requestSeen[req.Nonce] || len(w.requestSeen) > 5000 {
		return
	}
	w.requestSeen[req.Nonce] = true
	valid := false
	switch req.Operation {
	case WitnessChallenge:
		v, e := w.agent.call(ctx, NativePreflight, "", "", nil)
		valid = e == nil && v.Stage == "ready" && w.start.IsZero()
	case WitnessStart:
		valid = w.start.IsZero() && req.Chunk != "" && digest.MatchString(req.Chunk) && req.First == 0 && req.Last == 0
		if valid {
			w.start = now
			r.ElapsedNS = 0
		}
	case WitnessArmFault:
		if w.start.IsZero() || w.lease != nil || !nativeScenario(req.Scenario) || !digest.MatchString(req.Lease) {
			break
		}
		v, e := w.agent.call(ctx, NativeObserve, req.Scenario, req.Lease, nil)
		if e != nil || v.Stage != "prepared" {
			break
		}
		arm := WitnessArm{Run: w.g.RunID, Scenario: req.Scenario, Lease: req.Lease, Scope: nativeScope(w.g), IssuedUTC: now.UTC().Format(time.RFC3339Nano), ExpiresUTC: now.Add(nativeBudget(req.Scenario)).UTC().Format(time.RFC3339Nano), Process: w.process}
		arm.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(w.key, arm.canonical()))
		w.lease = &witnessLease{arm, now.Add(nativeBudget(req.Scenario))}
		r.Arm = &arm
		valid = true
	case WitnessRelease:
		if w.lease == nil || !now.Before(w.lease.deadline) || w.lease.arm.Lease != req.Lease || w.lease.arm.Scenario != req.Scenario {
			break
		}
		v, e := w.agent.call(ctx, NativeObserve, req.Scenario, req.Lease, nil)
		valid = e == nil && v.Stage == "committed" && v.Restored
		if valid {
			w.lease = nil
		}
	case WitnessAbort:
		if w.lease == nil || w.lease.arm.Lease != req.Lease || w.lease.arm.Scenario != req.Scenario {
			break
		}
		v, e := w.agent.call(ctx, NativeObserve, req.Scenario, req.Lease, nil)
		valid = e == nil && (v.Stage == "restored" || v.Stage == "committed")
		if valid {
			w.lease = nil
			w.failed = true
		}
	case WitnessCheckpoint, WitnessCollectionEnd, WitnessFinish:
		valid = !w.start.IsZero() && digest.MatchString(req.Chunk) && digest.MatchString(req.Tail) && req.First == w.lastEvent+1 && req.Last >= req.First && req.Previous == w.previous
		if req.Operation == WitnessCheckpoint {
			due := time.Duration(w.checkpoint+1) * time.Hour
			valid = valid && !w.collection && now.Sub(w.start) >= due && now.Sub(w.start) <= due+30*time.Second
			if valid {
				w.checkpoint++
			}
		}
		if req.Operation == WitnessCollectionEnd {
			_, duration := fullCampaignSlots(w.mode, w.g.controllerOnTarget())
			if w.mode.eventDriven() {
				target := time.Duration(req.DurationNS)
				minimum := shortestRun(w.mode, w.g.controllerOnTarget())
				valid = valid && minimum <= target && target <= duration
				duration = target
			} else {
				valid = valid && req.DurationNS == 0
			}
			valid = valid && !w.collection && now.Sub(w.start) >= duration && now.Sub(w.start) <= duration+30*time.Second && w.lease == nil
			if valid {
				w.collection = true
			}
		}
		if req.Operation == WitnessFinish {
			valid = valid && w.collection && w.lease == nil
			if valid {
				w.finished = true
			}
		}
		if valid {
			w.lastEvent = req.Last
		}
	}
	if !valid {
		return
	}
	r.Stage = "recorded"
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(w.key, r.canonical()))
	if e := saveWitnessReceipt(w.dir, r); e != nil {
		w.failed = true
		r.Stage = "refused"
		return
	}
	w.sequence = r.Sequence
	w.previous = hashLab(r.canonical())
	return
}
func saveWitnessReceipt(dir string, r WitnessReceipt) error {
	name := filepath.Join(dir, fmtWitnessSequence(r.Sequence))
	f, e := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	b, _ := json.Marshal(r)
	b = append(b, '\n')
	n, e := f.Write(b)
	if e == nil && n != len(b) {
		e = io.ErrShortWrite
	}
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e != nil {
		return e
	}
	if c != nil {
		return c
	}
	return nativeSyncDirectory(dir)
}
func fmtWitnessSequence(n uint64) string { return fmt.Sprintf("%06d.json", n) }
func (w *Witness) reverseExpired(ctx context.Context) {
	w.reverseLease(ctx, false)
}
func (w *Witness) reverseLease(ctx context.Context, force bool) {
	w.mu.Lock()
	l := w.lease
	if l == nil || (!force && time.Now().Before(l.deadline)) {
		w.mu.Unlock()
		return
	}
	copy := *l
	w.mu.Unlock()
	bounded, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	_, e := w.agent.call(bounded, NativeReverse, copy.arm.Scenario, copy.arm.Lease, nil)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failed = true // watchdog intervention invalidates, never rescues a PASS
	if e == nil && w.lease != nil && w.lease.arm.Lease == copy.arm.Lease {
		w.lease = nil
	}
}
func ServeWitness(ctx context.Context, address string, w *Witness) error {
	if ctx == nil || w == nil {
		return errors.New("witness_server_invalid")
	}
	if _, e := ObserverBase("http://" + address); e != nil {
		return e
	}
	l, e := net.Listen("tcp", address)
	if e != nil {
		return errors.New("witness_listener_failed")
	}
	server := &http.Server{Handler: w, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	work, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-t.C:
				w.reverseExpired(work)
			}
		}
	}()
	go func() { <-work.Done(); _ = server.Close() }()
	e = server.Serve(l)
	stop()
	<-done
	reversal, cancelReversal := context.WithTimeout(context.Background(), 90*time.Second)
	w.reverseLease(reversal, true)
	cancelReversal()
	l.Close()
	if ctx.Err() != nil || e == http.ErrServerClosed {
		return nil
	}
	return errors.New("witness_server_failed")
}

type witnessClient struct {
	mu       sync.Mutex
	base     string
	g        LabGuard
	key      Credential
	c        *http.Client
	t        *http.Transport
	previous string
	sequence uint64
	process  string
}

func newWitnessClient(base string, g LabGuard, key Credential) (*witnessClient, error) {
	base, e := ObserverBase(base)
	if e != nil || g.Faults == nil || len(key.value) < 32 {
		return nil, errors.New("witness_client_invalid")
	}
	c, t := loopbackClient(base, 32*time.Second)
	return &witnessClient{base: base, g: g, key: key, c: c, t: t}, nil
}
func (c *witnessClient) close() { c.t.CloseIdleConnections() }
func (c *witnessClient) call(ctx context.Context, req WitnessRequest) (WitnessReceipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	nonce, e := freshNonce()
	if e != nil {
		return WitnessReceipt{}, e
	}
	req.Schema = WitnessVersion
	req.Run = c.g.RunID
	req.Nonce = nonce
	req.Previous = c.previous
	b, _ := json.Marshal(req)
	r, _ := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/witness", bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+c.key.value)
	r.Header.Set("Accept-Encoding", "identity")
	x, e := c.c.Do(r)
	if e != nil {
		return WitnessReceipt{}, errors.New("witness_transport")
	}
	defer x.Body.Close()
	data, e := io.ReadAll(io.LimitReader(x.Body, 16385))
	var v WitnessReceipt
	decodeErr := decodeLab(data, &v)
	initialChallenge := req.Operation == WitnessChallenge && c.sequence == 0 && v.ElapsedNS == 0 && v.Sequence > 0
	if e != nil || len(data) > 16384 || x.StatusCode != 200 || decodeErr != nil || !v.verify(c.g.Faults.WitnessPublic) || v.Run != c.g.RunID || v.Scope != nativeScope(c.g) || v.Nonce != nonce || v.Operation != req.Operation || v.DurationNS != req.DurationNS || v.Request != hashLab(b) || v.Stage != "recorded" || (!initialChallenge && (v.Sequence != c.sequence+1 || v.Previous != c.previous)) || (c.process != "" && c.process != v.Process) {
		return v, errors.New("witness_receipt_invalid")
	}
	c.sequence = v.Sequence
	c.previous = hashLab(v.canonical())
	c.process = v.Process
	return v, nil
}
func validWitnessWire(r WitnessReceipt) bool {
	if r.Collector != "" && !digest.MatchString(r.Collector) {
		return false
	}
	s, e := base64.StdEncoding.DecodeString(r.Signature)
	if e != nil || len(s) != ed25519.SignatureSize || r.Schema != WitnessVersion || !labRun.MatchString(r.Run) || !labSession.MatchString(r.Nonce) || !digest.MatchString(r.Scope) || !digest.MatchString(r.Process) || !digest.MatchString(r.Request) || r.ElapsedNS < 0 || r.Sequence == 0 || r.Sequence > 5000 {
		return false
	}
	if r.Previous != "" && !digest.MatchString(r.Previous) {
		return false
	}
	if r.Chunk != "" && !digest.MatchString(r.Chunk) {
		return false
	}
	if r.Tail != "" && !digest.MatchString(r.Tail) {
		return false
	}
	if r.DurationNS < 0 || r.DurationNS != 0 && (!r.Mode.eventDriven() || r.Operation != WitnessCollectionEnd) ||
		r.Mode.eventDriven() && r.Operation == WitnessCollectionEnd && r.Stage == "recorded" && r.DurationNS == 0 {
		return false
	}
	if !r.Mode.Integrated() {
		return false
	}
	switch r.Operation {
	case WitnessChallenge:
		if r.Arm != nil || r.Chunk != "" || r.First != 0 || r.Last != 0 || r.Tail != "" {
			return false
		}
	case WitnessStart:
		if r.Arm != nil || !digest.MatchString(r.Chunk) || r.First != 0 || r.Last != 0 || r.Tail != "" {
			return false
		}
	case WitnessArmFault:
		if r.Stage == "recorded" && r.Arm == nil {
			return false
		}
		if r.Chunk != "" || r.First != 0 || r.Last != 0 || r.Tail != "" {
			return false
		}
	case WitnessRelease, WitnessAbort:
		if r.Arm != nil || r.Chunk != "" || r.First != 0 || r.Last != 0 || r.Tail != "" {
			return false
		}
	case WitnessCheckpoint, WitnessCollectionEnd, WitnessFinish:
		if r.Arm != nil || !digest.MatchString(r.Chunk) || !digest.MatchString(r.Tail) || r.First == 0 || r.Last < r.First {
			return false
		}
	default:
		return false
	}
	_, e = time.Parse(time.RFC3339Nano, r.UTC)
	return e == nil && (r.Stage == "recorded" || r.Stage == "refused")
}
