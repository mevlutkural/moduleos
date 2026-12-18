package genesis

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"
)

type labBackend interface {
	perform(context.Context, LabRequest) (LabObservation, string)
	close() error
}
type labJournal interface {
	begin(LabRequest, string) string
	finish(labEnvelope) error
	recovering() bool
	close() error
}

type LabAgent struct {
	mu        sync.Mutex
	guard     LabGuard
	key       Credential
	backend   labBackend
	journal   labJournal
	unlock    func() error
	hostLanes *hostLaneServer
}

func (a *LabAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/host-lane" {
		a.serveHostLane(w, r)
		return
	}
	if r.URL.Path == "/v1/fault" {
		a.serveFault(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if a.backend == nil || a.journal == nil || !a.guard.validate() || len(a.key.value) < 32 {
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"error":"lab_unavailable"}`)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != "POST" || r.URL.Path != "/v1/execute" || r.URL.RawQuery != "" || media != "application/json" || len(r.Header.Values("Authorization")) != 1 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.key.value)) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":"lab_request_refused"}`)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	var req LabRequest
	if err != nil || decodeLab(data, &req) != nil || !req.validate(a.guard.RunID) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":"lab_request_refused"}`)
		return
	}
	// One exclusive serialized writer; queued requests retain their HTTP deadline.
	if lockReadState(r.Context(), &a.mu) != nil {
		return
	}
	defer a.mu.Unlock()
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), labActionBudget(req.Action))
	defer cancel()
	receipt := LabReceipt{Schema: LabVersion, RunID: req.RunID, Sequence: req.Sequence, Action: req.Action, Request: hashLab(data), Status: "invalid", Reason: "internal"}
	if req.Application != "" {
		receipt.Target = &LabTarget{req.Application, req.AppID, req.Generation, req.Replicas, req.Image}
	}
	reason := a.journal.begin(req, receipt.Request)
	if reason == "ok" {
		if req.Action == LabRecover {
			a.hostLanes.fence(ctx)
		}
		observation, reason := a.backend.perform(ctx, req)
		if labReason(reason) && validLabObservation(observation) {
			receipt.Observation = observation
			receipt.Reason = reason
			if reason == "ok" {
				receipt.Status = "observed"
			}
		}
	} else if labReason(reason) {
		receipt.Reason = reason
	}
	if ctx.Err() != nil {
		receipt.Status = "invalid"
		receipt.Reason = "deadline"
	}
	receipt.ElapsedNS = int64(time.Since(start))
	envelope := a.boundEnvelope(receipt)
	if reason == "ok" && a.journal.finish(envelope) != nil {
		receipt.Status = "invalid"
		receipt.Reason = "journal_invalid"
		envelope = a.boundEnvelope(receipt)
	}
	_ = json.NewEncoder(w).Encode(envelope)
}

// ServeLab accepts only a literal loopback listener. Creating an agent and its
// private guard/journal is separate from starting a campaign or provisioning.
func ServeLab(ctx context.Context, address string, a *LabAgent) error {
	if ctx == nil || a == nil || a.backend == nil || a.journal == nil {
		return errors.New("lab_server_invalid")
	}
	base, err := ObserverBase("http://" + address)
	if err != nil {
		return errors.New("lab_server_invalid")
	}
	listener, err := net.Listen("tcp", base[len("http://"):])
	if err != nil {
		return errors.New("lab_listener_failed")
	}
	server := &http.Server{Handler: a, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	serveCtx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-serveCtx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(listener)
	_ = listener.Close()
	if ctx.Err() != nil {
		<-done
		return nil
	}
	if err == http.ErrServerClosed {
		return nil
	}
	return errors.New("lab_server_failed")
}
func (a *LabAgent) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hostLanes != nil {
		a.hostLanes.transport.CloseIdleConnections()
	}
	_ = a.backend.close()
	err := a.journal.close()
	if a.unlock != nil {
		_ = a.unlock()
	}
	return err
}

type LabClient struct {
	mu                  sync.Mutex
	base                string
	key                 Credential
	run, session        string
	sequence            uint64
	client              *http.Client
	transport           *http.Transport
	failed              bool
	readContinuity      bool
	expectedAgentPublic string
	observer            func(LabReceipt) error
}

func (c *LabClient) setObserver(f func(LabReceipt) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observer = f
}

func NewLabClient(base, run string, key Credential) (*LabClient, error) {
	base, err := ObserverBase(base)
	if err != nil || !labRun.MatchString(run) || len(key.value) < 32 {
		return nil, errors.New("lab_client_invalid")
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, errors.New("lab_client_invalid")
	}
	client, transport := loopbackClient(base, 45*time.Second)
	return &LabClient{base: base, key: key, run: run, session: hex.EncodeToString(nonce[:]), client: client, transport: transport}, nil
}
func (c *LabClient) Close() { c.transport.CloseIdleConnections() }
func (c *LabClient) Do(ctx context.Context, req LabRequest) (LabReceipt, error) {
	completed := false
	mark := func() {
		if !completed {
			captureObservation(ctx)
			completed = true
		}
	}
	defer func() {
		if !completed {
			mark()
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed {
		return LabReceipt{}, errors.New("lab_client_uncertain")
	}
	c.sequence++
	req.Schema = LabVersion
	req.RunID = c.run
	req.Session = c.session
	req.Sequence = c.sequence
	if !req.validate(c.run) {
		c.failed = true
		return LabReceipt{}, errors.New("lab_scope_invalid")
	}
	data, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(ctx, labActionBudget(req.Action)+5*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/execute", bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+c.key.value)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	var responseStarted atomic.Bool
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() { responseStarted.Store(true) }}))
	response, err := c.client.Do(r)
	if err != nil {
		mark()
		if responseStarted.Load() || !temporaryHTTPFailure(err) {
			c.failed = true
			return LabReceipt{}, errors.New("lab_response_invalid")
		}
		c.failed = !c.readContinuity || !labReadOnly(req.Action)
		return LabReceipt{}, errors.New("lab_transport")
	}
	defer response.Body.Close()
	// The closed lab protocol has no trailers. Reject declared fields before
	// body I/O, and unannounced fields again after EOF has populated Trailer.
	_, declaredTrailer := response.Header["Trailer"]
	if declaredTrailer || len(response.Trailer) != 0 {
		mark()
		c.failed = true
		return LabReceipt{}, errors.New("lab_response_invalid")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 16385))
	mark()
	var envelope labEnvelope
	media, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaErr != nil || len(response.Trailer) != 0 || len(body) > 16384 || response.StatusCode != 200 || len(response.Header.Values("Content-Type")) != 1 || media != "application/json" || len(response.Header.Values("Content-Encoding")) > 1 || (response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity") || decodeLab(body, &envelope) != nil {
		c.failed = true
		return LabReceipt{}, errors.New("lab_response_invalid")
	}
	receipt := envelope.Receipt
	canonical, _ := json.Marshal(receipt)
	if !hmac.Equal([]byte(envelope.MAC), []byte(labMAC(c.key.value, canonical))) || receipt.Schema != LabVersion || receipt.RunID != c.run || receipt.Sequence != c.sequence || receipt.Action != req.Action || receipt.Request != hashLab(data) || receipt.ElapsedNS < 0 || receipt.ElapsedNS > int64(labActionBudget(req.Action)+5*time.Second) || !labReason(receipt.Reason) || !validLabObservation(receipt.Observation) || (receipt.Status != "observed" && receipt.Status != "invalid") || (receipt.Status == "observed") != (receipt.Reason == "ok") {
		c.failed = true
		return LabReceipt{}, errors.New("lab_receipt_invalid")
	}
	if c.expectedAgentPublic != "" && !verifyLabSignature(receipt, c.expectedAgentPublic) {
		c.failed = true
		return LabReceipt{}, errors.New("lab_signature_invalid")
	}
	if receipt.Status != "observed" {
		return receipt, errors.New("lab_observation_invalid")
	}
	mark()
	if c.observer != nil && c.observer(receipt) != nil {
		return receipt, errors.New("lab_collector_invalid")
	}
	return receipt, nil
}
