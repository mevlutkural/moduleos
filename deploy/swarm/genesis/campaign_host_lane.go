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
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/swarm"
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
	mutating  chan struct{}
	bound     func(context.Context) string // the holder of the port, or empty
	fenced    atomic.Bool                  // a recovery took over
	g         LabGuard
	key       ed25519.PrivateKey
	collector string
}

func newHostLaneServer(base string, g LabGuard, key ed25519.PrivateKey, collector string, bound func(context.Context) string) *hostLaneServer {
	c, t := loopbackClient(base, 10*time.Second)
	return &hostLaneServer{base: base, client: c, transport: t, slots: make(chan struct{}, 6), mutating: make(chan struct{}, 6), bound: bound, g: g, key: key, collector: collector}
}

// fence refuses further mutations and waits for those already sent. It stays in
// place when the wait ends early.
func (h *hostLaneServer) fence(ctx context.Context) {
	if h == nil {
		return
	}
	h.fenced.Store(true)
	for held := range cap(h.mutating) {
		select {
		case h.mutating <- struct{}{}:
		case <-ctx.Done():
			for range held {
				<-h.mutating
			}
			return
		}
	}
	for range cap(h.mutating) {
		<-h.mutating
	}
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

// dial opens the connection that carries a credential. While one and the same
// container holds the port before and after the dial, no other process can have
// accepted it. The returned duration leaves the checks out.
func (h *hostLaneServer) dial(ctx context.Context) (net.Conn, time.Duration, error) {
	holder := h.bound(ctx)
	if holder == "" {
		return nil, 0, errHostLaneInvalid
	}
	start := time.Now()
	conn, err := h.transport.DialContext(ctx, "tcp", strings.TrimPrefix(h.base, "http://"))
	dialled := time.Since(start)
	if err != nil {
		return nil, 0, err
	}
	if h.bound(ctx) != holder {
		conn.Close()
		return nil, 0, errHostLaneInvalid
	}
	return conn, dialled, nil
}

// laneBound names the running control-plane container that holds the port now.
// The service keeps its declaration also while no task is running.
func (h *labHost) laneBound(ctx context.Context, host string, port uint64) string {
	origin, e := netip.ParseAddr(host)
	if e != nil || port == 0 || !h.dedicatedHost() {
		return ""
	}
	info, e := h.cli.Info(ctx, client.InfoOptions{})
	if e != nil || info.Info.ID != h.g.EngineID {
		return ""
	}
	s, e := h.cli.ServiceInspect(ctx, h.g.ControlServiceID, client.ServiceInspectOptions{})
	if e != nil || s.Service.ID != h.g.ControlServiceID || s.Service.Spec.EndpointSpec == nil || s.Service.Spec.TaskTemplate.ContainerSpec == nil || s.Service.Spec.TaskTemplate.ContainerSpec.Image != h.g.CandidateReference {
		return ""
	}
	declared, mode := false, swarm.PortConfigPublishModeHost
	for _, p := range s.Service.Spec.EndpointSpec.Ports {
		if uint64(p.PublishedPort) == port && string(p.Protocol) == "tcp" {
			declared, mode = true, p.PublishMode
		}
	}
	if !declared || mode != swarm.PortConfigPublishModeHost {
		// The routing mesh serves addresses that Docker does not report.
		return ""
	}
	tasks, e := h.cli.TaskList(ctx, client.TaskListOptions{Filters: client.Filters{}.Add("service", h.g.ControlServiceID).Add("desired-state", "running")})
	if e != nil {
		return ""
	}
	for _, t := range tasks.Items {
		if t.ServiceID != h.g.ControlServiceID || t.Status.State != swarm.TaskStateRunning || t.Status.ContainerStatus == nil {
			continue
		}
		c, e := h.cli.ContainerInspect(ctx, t.Status.ContainerStatus.ContainerID, client.ContainerInspectOptions{})
		if e != nil || c.Container.State == nil || !c.Container.State.Running || c.Container.Image != h.g.CandidateConfig {
			continue
		}
		if c.Container.NetworkSettings == nil {
			continue
		}
		for target, bindings := range c.Container.NetworkSettings.Ports {
			for _, b := range bindings {
				// The wildcard address holds the port for every address of its family.
				address := b.HostIP == origin || b.HostIP.IsUnspecified() && b.HostIP.Is4() == origin.Is4()
				if target.Proto() == "tcp" && address && b.HostPort == strconv.FormatUint(port, 10) {
					return c.Container.ID
				}
			}
		}
	}
	return ""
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
	a.hostLanes = newHostLaneServer(base, h.g, h.native.key, h.collector, func(ctx context.Context) string { return h.laneBound(ctx, u.Hostname(), port) })
	a.hostLanes.fenced.Store(h.recovery)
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
	if req.Operation == "version" && req.SlotNS == 0 && h.bound(ctx) == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	secret := r.Header.Get("X-Genesis-Lane-Credential")
	isApp := req.App != ""
	if isApp != (len(r.Header.Values("X-Genesis-Lane-Credential")) == 1) || isApp && (len(secret) < 32 || len(secret) > 4096) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	release := func() {}
	if req.Operation == "scale" {
		// Taken before the check, so a fence that follows waits for this request.
		select {
		case h.mutating <- struct{}{}:
			release = sync.OnceFunc(func() { <-h.mutating })
			defer release()
		case <-ctx.Done():
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if h.fenced.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	client, dialled := h.client, time.Duration(0)
	if isApp {
		conn, spent, err := h.dial(ctx)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer conn.Close()
		dialled = spent
		// The request can use this connection only, and only once.
		var used atomic.Bool
		transport := h.transport.Clone()
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			if used.Swap(true) {
				return nil, errHostLaneInvalid
			}
			return conn, nil
		}
		client = &http.Client{Transport: transport, Timeout: h.client.Timeout, CheckRedirect: h.client.CheckRedirect}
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
	response, err := client.Do(up)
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
	latency := int64(dialled + time.Since(start))
	release() // a slow reader of the reply does not hold up a takeover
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
	responseBody, err = laneBody(req.Operation, req.App, response.StatusCode, responseBody)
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

var (
	laneStates     = []string{"pending", "ready", "reconciling", "running", "stopped", "degraded", "failed", "deleting"}
	laneCodes      = []string{"", "shutting_down", "database_unavailable", "docker_unavailable", "swarm_unavailable", "ingress_network_unavailable"}
	laneComponents = []string{"ready", "not_checked", "not_required", "unavailable"}
)

// laneBody rebuilds a response from the fields that the controller checks, each
// in its own format. An unexpected body does not leave the agent; other statuses
// carry no body.
func laneBody(operation, app string, code int, body []byte) ([]byte, error) {
	var typed any
	valid := true
	image := func(s string) bool { return pinnedImage.MatchString(s) }
	switch {
	case operation == "read" && code == 200:
		var a replayApp
		valid = selected(body, &a) == nil && uuidText.MatchString(a.ID) && uuidText.MatchString(a.ProjectID) && a.Name == app && image(a.Image) && (a.ObservedImage == "" || image(a.ObservedImage))
		valid = valid && slices.Contains(laneStates, a.ObservedState) && (a.DesiredRunState == "running" || a.DesiredRunState == "stopped")
		typed = a
	case operation == "scale" && code == 202:
		var a struct {
			Operation  string `json:"operation"`
			Resource   string `json:"resource"`
			Status     string `json:"status"`
			Generation int64  `json:"generation"`
		}
		valid = strict(body, &a) == nil && a.Operation == "scale" && a.Resource == app && a.Status == "accepted"
		typed = a
	case operation == string(LiveProbe) && code == 200:
		var a liveWire
		valid = strict(body, &a) == nil && a.Status == "live"
		typed = a
	case operation == string(VersionProbe) && code == 200:
		var a ExpectedBuild
		valid = strict(body, &a) == nil && buildVersion.MatchString(a.Version) && revision.MatchString(a.Commit)
		if _, err := time.Parse(time.RFC3339, a.BuildDate); err != nil {
			valid = false
		}
		typed = a
	case operation == string(ReadyProbe) && (code == 200 || code == 503):
		var a readyWire
		var c componentsWire
		if strict(body, &a) != nil || strict(a.Components, &c) != nil {
			if code == 503 {
				return nil, nil // a proxy or a stopping process; the status counts
			}
			return nil, errHostLaneInvalid
		}
		valid = (a.Status == "ready" || a.Status == "not_ready") && slices.Contains(laneCodes, a.Code)
		for _, v := range []string{c.Database, c.Docker, c.Swarm, c.Ingress} {
			valid = valid && slices.Contains(laneComponents, v)
		}
		a.Components, _ = json.Marshal(c)
		typed = a
	default:
		return nil, nil
	}
	if !valid {
		return nil, errHostLaneInvalid
	}
	return json.Marshal(typed)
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
