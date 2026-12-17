package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"
)

type hostLaneRequest struct {
	Run       string `json:"run"`
	Nonce     string `json:"nonce"`
	Operation string `json:"operation"`
	App       string `json:"app,omitempty"`
	Match     string `json:"match,omitempty"`
	Replicas  int    `json:"replicas,omitempty"`
	SlotNS    int64  `json:"slot_ns"`
	TimeoutNS int64  `json:"timeout_ns"`
}

type HostLaneReceipt struct {
	Run       string   `json:"run"`
	Scope     string   `json:"scope"`
	Collector string   `json:"collector"`
	Nonce     string   `json:"nonce"`
	Operation string   `json:"operation"`
	App       string   `json:"app,omitempty"`
	SlotNS    int64    `json:"slot_ns"`
	LatencyNS int64    `json:"latency_ns"`
	HTTP      int      `json:"http"`
	Tag       TagProof `json:"tag"`
	Body      string   `json:"body"`
	Signature string   `json:"signature"`
}

func (r HostLaneReceipt) canonical() []byte {
	r.Signature = ""
	b, _ := json.Marshal(r)
	return append([]byte("genesis-host-lane-v1\n"), b...)
}

func (r HostLaneReceipt) verify(g LabGuard, collector string) bool {
	if g.Faults == nil || r.Run != g.RunID || r.Scope != nativeScope(g) || !digest.MatchString(r.Collector) || collector != "" && collector != r.Collector || !labSession.MatchString(r.Nonce) || r.LatencyNS < 0 || r.LatencyNS > int64(10*time.Second) || r.HTTP < 200 || r.HTTP > 599 || !digest.MatchString(r.Body) {
		return false
	}
	pub, ok := publicKey(g.Faults.AgentPublic)
	sig, err := base64.StdEncoding.DecodeString(r.Signature)
	return ok && err == nil && ed25519.Verify(pub, r.canonical(), sig)
}

func hostLaneFixture(run, app string) bool {
	s, ok := strings.CutPrefix(app, run+"-p")
	return ok && len(s) == 3 && s[0] >= '0' && s[0] <= '3' && s[1] == 'a' && s[2] >= '0' && s[2] <= '2'
}

func (r hostLaneRequest) valid(run string) bool {
	if r.Run != run || !labSession.MatchString(r.Nonce) || r.SlotNS < 0 || r.TimeoutNS <= 0 || r.TimeoutNS > int64(10*time.Second) {
		return false
	}
	switch r.Operation {
	case "live", "ready", "version":
		return r.App == "" && r.Match == "" && r.Replicas == 0
	case "read":
		return hostLaneFixture(run, r.App) && r.Match == "" && r.Replicas == 0
	case "scale":
		tag, err := parseTag(r.Match)
		return hostLaneFixture(run, r.App) && r.SlotNS > 0 && err == nil && tag.ID != "" && (r.Replicas == 1 || r.Replicas == 2)
	default:
		return false
	}
}

func laneJSON(h http.Header) bool {
	media, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	enc := h.Get("Content-Encoding")
	return media == "application/json" && (enc == "" || enc == "identity")
}

func verifyHostLaneSample(e CampaignEvent, g LabGuard, required bool, collector string) bool {
	if e.Sample == nil {
		return true
	}
	r := e.Sample
	switch r.Lane {
	case ReadLane, MutationLane, ProbeLane:
	default:
		return r.HostTiming == nil
	}
	healthy := r.Status == "healthy" || r.Status == "mutation_accepted"
	if r.Lane == ProbeLane && (r.Probe == directCanary || r.Probe == ingressCanary) {
		return r.HostTiming == nil
	}
	p := r.HostTiming
	if !healthy || !required {
		return p == nil
	}
	if p == nil || !p.verify(g, collector) || p.SlotNS != e.ScheduledNS || p.LatencyNS != r.LatencyNS || p.HTTP != r.HTTP {
		return false
	}
	switch r.Lane {
	case ReadLane:
		return p.Operation == "read" && p.HTTP == 200 && hostLaneFixture(g.RunID, p.App) && p.Tag.ID == r.Identity && p.Tag.Generation == r.Generation
	case MutationLane:
		return p.Operation == "scale" && p.HTTP == 202 && hostLaneFixture(g.RunID, p.App) && p.Tag.ID == r.Identity && p.Tag.Generation == r.Generation
	default:
		return p.Operation == string(r.Probe) && p.HTTP == 200 && p.App == "" && p.Tag == (TagProof{})
	}
}

type hostLaneEnvelope struct {
	Receipt HostLaneReceipt `json:"receipt"`
	Body    []byte          `json:"response"`
	ETag    string          `json:"etag"`
}

type hostLaneServer struct {
	base      string
	client    *http.Client
	transport *http.Transport
	slots     chan struct{}
	bound     func(context.Context) bool
	g         LabGuard
	key       ed25519.PrivateKey
	collector string
}

func newHostLaneServer(base string, g LabGuard, key ed25519.PrivateKey, collector string, bound func(context.Context) bool) *hostLaneServer {
	c, t := loopbackClient(base, 10*time.Second)
	return &hostLaneServer{base, c, t, make(chan struct{}, 6), bound, g, key, collector}
}

// HostLaneOrigin reads the optional private origin alongside the actual guard.
// This lets the reboot-supervised unit retain its reviewed command line.
func HostLaneOrigin(guardPath string) (string, error) {
	path := filepath.Join(filepath.Dir(guardPath), "lane-api-origin")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	data, err := privateLabRead(path, 128)
	if err != nil {
		return "", errors.New("host_lane_configuration_invalid")
	}
	return ObserverBase(strings.TrimSpace(string(data)))
}

// EnableHostLanes fixes the upstream at startup. The authenticated read-only
// preflight checks the actual bound service port before the controller starts.
func (a *LabAgent) EnableHostLanes(origin string) error {
	base, err := ObserverBase(origin)
	h, ok := a.backend.(*labHost)
	if err != nil || !ok || h.native == nil || a.hostLanes != nil {
		return errors.New("host_lane_configuration_invalid")
	}
	u, _ := url.Parse(base)
	port, _ := strconv.ParseUint(u.Port(), 10, 32)
	a.hostLanes = newHostLaneServer(base, h.g, h.native.key, h.collector, func(ctx context.Context) bool {
		if !h.dedicatedHost() {
			return false
		}
		info, e := h.cli.Info(ctx, client.InfoOptions{})
		if e != nil || info.Info.ID != h.g.EngineID {
			return false
		}
		s, e := h.cli.ServiceInspect(ctx, h.g.ControlServiceID, client.ServiceInspectOptions{})
		if e != nil || s.Service.ID != h.g.ControlServiceID || s.Service.Spec.EndpointSpec == nil || s.Service.Spec.TaskTemplate.ContainerSpec == nil || s.Service.Spec.TaskTemplate.ContainerSpec.Image != h.g.CandidateReference {
			return false
		}
		for _, p := range s.Service.Spec.EndpointSpec.Ports {
			if uint64(p.PublishedPort) == port && string(p.Protocol) == "tcp" {
				return true
			}
		}
		return false
	})
	return nil
}

func (a *LabAgent) serveHostLane(w http.ResponseWriter, r *http.Request) {
	h := a.hostLanes
	if h == nil || r.Method != "POST" || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Authorization")) != 1 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.key.value)) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	defer r.Body.Close()
	data, e := io.ReadAll(r.Body)
	var req hostLaneRequest
	if e != nil || decodeLab(data, &req) != nil || !req.valid(h.g.RunID) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(req.TimeoutNS))
	defer cancel()
	if req.Operation == "version" && req.SlotNS == 0 && !h.bound(ctx) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	secret := r.Header.Get("X-Genesis-Lane-Credential")
	isApp := req.App != ""
	if isApp != (len(r.Header.Values("X-Genesis-Lane-Credential")) == 1) || isApp && (len(secret) < 32 || len(secret) > 256) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	method, path := http.MethodGet, "/api/v1/"+req.Operation
	var body []byte
	if isApp {
		path = "/api/v1/apps/" + req.App
	}
	if req.Operation == "scale" {
		method, path = http.MethodPost, path+"/scale"
		body = []byte(`{"replicas":` + strconv.Itoa(req.Replicas) + `}`)
	}
	start := time.Now()
	up, _ := http.NewRequestWithContext(ctx, method, h.base+path, bytes.NewReader(body))
	up.Header.Set("Accept", "application/json")
	up.Header.Set("Accept-Encoding", "identity")
	if isApp {
		up.Header.Set("Authorization", "Bearer "+secret)
	}
	if body != nil {
		up.Header.Set("Content-Type", "application/json")
		up.Header.Set("If-Match", req.Match)
	}
	response, err := h.client.Do(up)
	if err != nil {
		if ctx.Err() == nil && !temporaryHTTPFailure(err) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	latency := int64(time.Since(start))
	if err != nil && temporaryHTTPFailure(err) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil || len(responseBody) > 65536 || (response.StatusCode == 200 || response.StatusCode == 202) && !laneJSON(response.Header) || len(response.Header.Values("ETag")) > 1 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	etag := response.Header.Get("ETag")
	tag, err := parseTag(etag)
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	receipt := HostLaneReceipt{Run: h.g.RunID, Scope: nativeScope(h.g), Collector: h.collector, Nonce: req.Nonce, Operation: req.Operation, App: req.App, SlotNS: req.SlotNS, LatencyNS: latency, HTTP: response.StatusCode, Tag: tag, Body: hashLab(responseBody)}
	receipt.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(h.key, receipt.canonical()))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(hostLaneEnvelope{receipt, responseBody, etag})
}

type hostLaneClient struct {
	base      string
	g         LabGuard
	key       Credential
	collector string
	client    *http.Client
	transport *http.Transport
}

func newHostLaneClient(base string, g LabGuard, key Credential, collector string) *hostLaneClient {
	c, t := loopbackClient(base, 10*time.Second)
	return &hostLaneClient{base, g, key, collector, c, t}
}

func (c *hostLaneClient) call(ctx context.Context, req hostLaneRequest, credential Credential) (apiResponse, *HostLaneReceipt, error) {
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	req.Run, req.Nonce = c.g.RunID, hex.EncodeToString(n[:])
	deadline, ok := ctx.Deadline()
	if !ok {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	req.TimeoutNS = int64(min(10*time.Second, time.Until(deadline)))
	if req.TimeoutNS <= 0 {
		return apiResponse{}, nil, context.DeadlineExceeded
	}
	if !req.valid(c.g.RunID) {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	body, _ := json.Marshal(req)
	r, _ := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/host-lane", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+c.key.value)
	if req.App != "" {
		r.Header.Set("X-Genesis-Lane-Credential", credential.value)
	}
	x, e := c.client.Do(r)
	if e != nil {
		return apiResponse{}, nil, e
	}
	defer x.Body.Close()
	if x.StatusCode == http.StatusServiceUnavailable {
		return apiResponse{}, nil, errHostLaneUnavailable
	}
	if x.StatusCode != http.StatusOK {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	data, e := io.ReadAll(io.LimitReader(x.Body, 96<<10))
	var env hostLaneEnvelope
	if e != nil {
		return apiResponse{}, nil, e
	}
	if len(data) == 96<<10 || decodeLab(data, &env) != nil {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	p := env.Receipt
	tag, tagErr := parseTag(env.ETag)
	if tagErr != nil || tag != p.Tag || !p.verify(c.g, c.collector) || p.Nonce != req.Nonce || p.Operation != req.Operation || p.App != req.App || p.SlotNS != req.SlotNS || p.Body != hashLab(env.Body) || len(env.Body) > 65536 {
		return apiResponse{}, nil, errHostLaneInvalid
	}
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	if env.ETag != "" {
		h.Set("ETag", env.ETag)
	}
	return apiResponse{p.HTTP, h, env.Body, p.LatencyNS}, &p, nil
}

var (
	errHostLaneInvalid     = errors.New("api_protocol")
	errHostLaneUnavailable = errors.New("host_lane_unavailable")
)

type hostLaneJobKey struct{}
type hostLaneJob struct {
	at      int64
	receipt *HostLaneReceipt
}
