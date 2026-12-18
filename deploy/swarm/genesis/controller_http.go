package genesis

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// streamRollover renews a stream before SSE_MAX_DURATION (default 30 minutes).
const streamRollover = 25 * time.Minute

// scaleDeadline bounds the convergence of one accepted scale.
const scaleDeadline = 120 * time.Second

type controllerApp struct {
	mu                sync.Mutex
	mutationMu        sync.Mutex // baseline observation excludes mutations, not reads
	app               replayApp
	changed           time.Time
	uncertain         bool
	convergencePaused atomic.Bool
}
type httpController struct {
	o          ControllerOptions
	client     *http.Client
	transport  *http.Transport
	apps       []*controllerApp
	run        string
	calls      atomic.Uint64
	credential atomic.Pointer[Credential]
	observerMu sync.RWMutex
	observer   func(string, string, []byte, string, string, string, apiResponse) error
	proofClass string
	hostLanes  *hostLaneClient
}

func newHTTPController(o ControllerOptions) *httpController {
	if base, err := ObserverBase(o.BaseURL); err == nil {
		o.BaseURL = base
	}
	client, transport := loopbackClient(o.BaseURL, o.RequestTimeout)
	b := &httpController{o: o, client: client, transport: transport}
	b.setCredential(o.Credential)
	return b
}
func (b *httpController) setCredential(c Credential) { b.credential.Store(&c) }
func (b *httpController) currentCredential() Credential {
	if p := b.credential.Load(); p != nil {
		return *p
	}
	return Credential{}
}
func (b *httpController) close() { b.transport.CloseIdleConnections() }
func (b *httpController) call(ctx context.Context, method, path string, body []byte, tag string, auth bool) (apiResponse, error) {
	completed := false
	mark := func() { captureObservation(ctx); completed = true }
	defer func() {
		if !completed {
			mark()
		}
	}()
	start := time.Now()
	credential := b.currentCredential()
	if b.calls.Add(1) > 200000 {
		return apiResponse{}, errors.New("request_budget")
	}
	requestCtx, cancel := context.WithTimeout(ctx, b.o.RequestTimeout)
	defer cancel()
	if job, ok := ctx.Value(hostLaneJobKey{}).(*hostLaneJob); ok && b.hostLanes != nil {
		req := hostLaneRequest{SlotNS: job.at}
		name := strings.TrimPrefix(path, "/api/v1/apps/")
		switch {
		case !auth && method == "GET":
			req.Operation = strings.TrimPrefix(path, "/api/v1/")
		case auth && method == "GET":
			req.Operation, req.App = "read", name
		case auth && method == "POST":
			var scale struct {
				Replicas int `json:"replicas"`
			}
			if !strings.HasSuffix(name, "/scale") || strict(body, &scale) != nil {
				return apiResponse{}, errHostLaneInvalid
			}
			req.Operation, req.App, req.Match, req.Replicas = "scale", strings.TrimSuffix(name, "/scale"), tag, scale.Replicas
		default:
			return apiResponse{}, errHostLaneInvalid
		}
		result, proof, err := b.hostLanes.call(requestCtx, req, credential)
		mark()
		if err != nil {
			return apiResponse{}, err
		}
		job.receipt = proof
		if err = b.observe(method, path, body, tag, "", b.authClass(credential), result); err != nil {
			return apiResponse{}, err
		}
		return result, nil
	}
	r, err := http.NewRequestWithContext(requestCtx, method, b.o.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return apiResponse{}, errors.New("api_request")
	}
	if auth {
		r.Header.Set("Authorization", "Bearer "+credential.value)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if tag != "" {
		r.Header.Set("If-Match", tag)
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	response, err := b.client.Do(r)
	classify := func(err error) error {
		if requestFailure(requestCtx, err) == TimedOut {
			return context.DeadlineExceeded
		}
		if requestCtx.Err() == context.Canceled {
			return context.Canceled
		}
		if !temporaryHTTPFailure(err) {
			return errors.New("api_protocol")
		}
		return errors.New("api_transport")
	}
	if err != nil {
		mark()
		if e := b.observe(method, path, body, tag, "", b.authClass(credential), apiResponse{header: make(http.Header), latency: int64(time.Since(start))}); e != nil {
			return apiResponse{}, e
		}
		return apiResponse{}, classify(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	mark()
	if err != nil {
		return apiResponse{}, classify(err)
	}
	if len(data) > 65536 {
		return apiResponse{}, errors.New("api_body")
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if (response.StatusCode == 200 || response.StatusCode == 201 || response.StatusCode == 202) && (media != "application/json" || (response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity")) {
		return apiResponse{}, errors.New("api_body")
	}
	result := apiResponse{response.StatusCode, response.Header, data, int64(time.Since(start))}
	if e := b.observe(method, path, body, tag, "", b.authClass(credential), result); e != nil {
		return apiResponse{}, e
	}
	return result, nil
}
func (b *httpController) authClass(c Credential) string {
	if b.proofClass != "" {
		return b.proofClass
	}
	if c.value == b.o.Credential.value {
		return "primary"
	}
	return "replacement"
}
func (b *httpController) setObserver(fn func(string, string, []byte, string, string, string, apiResponse) error) {
	b.observerMu.Lock()
	defer b.observerMu.Unlock()
	b.observer = fn
}
func (b *httpController) observe(m, p string, body []byte, tag, key, auth string, r apiResponse) error {
	b.observerMu.RLock()
	defer b.observerMu.RUnlock()
	if b.observer == nil {
		return nil
	}
	return b.observer(m, p, body, tag, key, auth, r)
}
func (b *httpController) app(ctx context.Context, name string) (replayApp, string, error) {
	a, t, _, e := b.appResponse(ctx, name)
	return a, t, e
}
func (b *httpController) appResponse(ctx context.Context, name string) (replayApp, string, int64, error) {
	r, err := b.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
	var app replayApp
	if err != nil {
		return app, "", 0, err
	}
	if r.code != 200 {
		return app, "", 0, errors.New("application_read")
	}
	if selected(r.body, &app) != nil {
		return app, "", 0, errors.New("application_protocol")
	}
	tag := fmt.Sprintf(`"app:%s:%d"`, app.ID, app.DesiredGeneration)
	if len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != tag {
		return app, "", 0, errors.New("application_etag")
	}
	return app, tag, r.latency, nil
}

func (b *httpController) prepare(ctx context.Context, run string, emit func(ControllerRow) error) error {
	if !controllerFixture.MatchString(run) {
		return errors.New("fixture_invalid")
	}
	b.run = run
	for _, probe := range []ProbeID{VersionProbe, LiveProbe, ReadyProbe} {
		r, err := b.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", false)
		if err != nil || validateProbe(probe, r.code, "application/json", "", r.body, b.o.Expected) != Healthy {
			return errors.New("preflight_failed")
		}
	}
	project := run + "-p0"
	if emit(ControllerRow{Lane: SetupLane, Status: "fixture_intent", Fixture: project}) != nil {
		return errors.New("evidence_failed")
	}
	r, err := b.call(ctx, "GET", "/api/v1/projects/"+project, nil, "", true)
	if err != nil || r.code != 404 {
		return errors.New("project_not_absent")
	}
	data, _ := json.Marshal(struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}{project, project})
	r, err = b.call(ctx, "POST", "/api/v1/projects", data, "", true)
	var p struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err != nil || r.code != 201 || selected(r.body, &p) != nil || !uuidText.MatchString(p.ID) || p.Slug != project {
		return errors.New("project_create")
	}
	if emit(ControllerRow{Lane: SetupLane, Status: "fixture_retained", Fixture: project, Identity: p.ID}) != nil {
		return errors.New("evidence_failed")
	}
	for n := 0; n < 2; n++ {
		name := fmt.Sprintf("%sa%d", project, n)
		if emit(ControllerRow{Lane: SetupLane, Status: "fixture_intent", Fixture: name}) != nil {
			return errors.New("evidence_failed")
		}
		r, err = b.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
		if err != nil || r.code != 404 {
			return errors.New("application_not_absent")
		}
		data, _ = json.Marshal(struct {
			Name     string            `json:"name"`
			Project  string            `json:"project_slug"`
			Image    string            `json:"image"`
			Replicas int               `json:"replicas"`
			Expose   bool              `json:"expose"`
			Env      map[string]string `json:"env_vars"`
		}{name, project, b.o.FixtureImage, 1, false, map[string]string{"OPS_MARKER": run, "OPS_CRASH": "0"}})
		r, err = b.call(ctx, "POST", "/api/v1/apps", data, "", true)
		var a replayApp
		if err != nil || r.code != 201 || selected(r.body, &a) != nil || !uuidText.MatchString(a.ID) || a.ProjectID != p.ID || a.Name != name || a.DesiredGeneration != 1 || a.Replicas != 1 || imageDigest(a.Image) != imageDigest(b.o.FixtureImage) {
			return errors.New("application_create")
		}
		owned := &controllerApp{app: a}
		b.apps = append(b.apps, owned)
		if emit(ControllerRow{Lane: SetupLane, Status: "fixture_retained", Fixture: name, Identity: a.ID, Generation: 1}) != nil {
			return errors.New("evidence_failed")
		}
		if err := pollReplay(ctx, 500*time.Millisecond, func() (bool, error) {
			current, _, err := b.app(ctx, name)
			if err != nil {
				return false, err
			}
			if !owned.matches(current) {
				return false, errors.New("identity_mismatch")
			}
			return current.ObservedGeneration == 1 && current.ObservedState == "running" && imageDigest(current.ObservedImage) == imageDigest(b.o.FixtureImage), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *controllerApp) matches(now replayApp) bool {
	return now.ID == a.app.ID && now.Name == a.app.Name && now.ProjectID == a.app.ProjectID && now.DesiredGeneration == a.app.DesiredGeneration && now.Replicas == a.app.Replicas && now.DesiredRunState == "running" && imageDigest(now.Image) == imageDigest(a.app.Image) && now.ObservedGeneration >= 0 && now.ObservedGeneration <= now.DesiredGeneration
}

func (b *httpController) execute(ctx context.Context, j controllerJob) []ControllerRow {
	start := time.Now()
	if j.lane == ScenarioLane {
		return b.replay(ctx, j)
	}
	if j.lane == ProbeLane {
		var rows []ControllerRow
		for _, probe := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
			startProbeCapture(ctx, probe)
			begin := time.Now()
			r, err := b.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", false)
			status := Healthy
			if err != nil {
				status = requestFailure(ctx, err)
			} else {
				status = validateProbe(probe, r.code, "application/json", "", r.body, b.o.Expected)
			}
			row := ControllerRow{Lane: ProbeLane, Probe: probe, Status: string(status), HTTP: r.code, LatencyNS: int64(time.Since(begin))}
			if r.code != 0 && b.hostLanes != nil {
				row.LatencyNS = r.latency
			}
			if job, ok := ctx.Value(hostLaneJobKey{}).(*hostLaneJob); ok && status == Healthy {
				row.HostTiming = job.receipt
			}
			row = capturedObservation(ctx, row)
			rows = append(rows, row)
		}
		return rows
	}
	if len(b.apps) != 2 && !((b.o.Mode.Integrated()) && len(b.apps) == 12) {
		return []ControllerRow{{Lane: j.lane, Status: "invalid"}}
	}
	a := b.apps[(j.slot-1)%uint64(len(b.apps))]
	if j.lane == MutationLane {
		if err := lockReadState(ctx, &a.mutationMu); err != nil {
			return []ControllerRow{{Lane: MutationLane, Status: string(requestFailure(ctx, err))}}
		}
		defer a.mutationMu.Unlock()
	}
	if j.lane == ReadLane {
		if err := lockReadState(ctx, &a.mu); err != nil {
			return []ControllerRow{{Lane: ReadLane, Status: string(requestFailure(ctx, err)), LatencyNS: int64(time.Since(start))}}
		}
	} else {
		if err := lockReadState(ctx, &a.mu); err != nil {
			return []ControllerRow{{Lane: MutationLane, Status: string(requestFailure(ctx, err))}}
		}
	}
	defer a.mu.Unlock()
	if a.uncertain {
		return []ControllerRow{{Lane: j.lane, Status: "invalid"}}
	}
	current, tag, latency, err := b.appResponse(ctx, a.app.Name)
	row := ControllerRow{Lane: j.lane, Status: "unavailable", LatencyNS: int64(time.Since(start))}
	if err != nil {
		row.Status = string(requestFailure(ctx, err))
		return []ControllerRow{row}
	}
	row.HTTP = 200
	row.LatencyNS = latency
	row.Identity = current.ID
	row.Generation = current.DesiredGeneration
	// Only a running application with the expected image proves a generation.
	if current.ObservedState == "running" && imageDigest(current.ObservedImage) == imageDigest(b.o.FixtureImage) {
		row.ObservedGeneration = current.ObservedGeneration
	}
	if !a.matches(current) {
		row.Status = "identity_mismatch"
		return []ControllerRow{row}
	}
	// A first successful observation after the deadline cannot prove that
	// convergence happened within it, even if the application is healthy now.
	if !a.convergencePaused.Load() && !a.changed.IsZero() && time.Since(a.changed) > scaleDeadline {
		row.Status = "failed"
		if current.ObservedGeneration == current.DesiredGeneration && current.ObservedState == "running" && imageDigest(current.ObservedImage) == imageDigest(b.o.FixtureImage) {
			row.Status = "invalid" // timing is unknown, not a witnessed product failure
		}
		return []ControllerRow{row}
	}
	if current.ObservedGeneration == current.DesiredGeneration && current.ObservedState == "running" && imageDigest(current.ObservedImage) == imageDigest(b.o.FixtureImage) {
		a.changed = time.Time{}
	}
	if j.lane == ReadLane {
		row.Status = "healthy"
		return []ControllerRow{row}
	}
	if j.lane != MutationLane {
		row.Status = "invalid"
		return []ControllerRow{row}
	}
	if !a.changed.IsZero() {
		row.Status = "invalid"
		return []ControllerRow{row}
	}
	replicas := 1
	if current.Replicas == 1 {
		replicas = 2
	}
	payload, _ := json.Marshal(struct {
		Replicas int `json:"replicas"`
	}{replicas})
	a.uncertain = true
	sent := time.Now()
	r, err := b.call(ctx, "POST", "/api/v1/apps/"+current.Name+"/scale", payload, tag, true)
	var accepted struct {
		Operation  string `json:"operation"`
		Resource   string `json:"resource"`
		Status     string `json:"status"`
		Generation int64  `json:"generation"`
	}
	row.HTTP = r.code
	row.LatencyNS = r.latency
	if err != nil {
		row.Status = string(requestFailure(ctx, err))
		return []ControllerRow{row}
	}
	if r.code != 202 || strict(r.body, &accepted) != nil || accepted.Operation != "scale" || accepted.Resource != current.Name || accepted.Status != "accepted" || accepted.Generation != current.DesiredGeneration+1 || len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != fmt.Sprintf(`"app:%s:%d"`, current.ID, accepted.Generation) {
		row.Status = "failed"
		return []ControllerRow{row}
	}
	a.app.DesiredGeneration = accepted.Generation
	a.uncertain = false
	a.app.Replicas = replicas
	a.changed = sent.Add(time.Duration(r.latency)) // the response, as the offline reader counts
	row.Status = "mutation_accepted"
	row.Generation = accepted.Generation
	return []ControllerRow{row}
}

// No goroutine waits behind a mutex after its immutable read-slot deadline.
// Only the already-bounded read worker owns this ticker and it always stops it.
func lockReadState(ctx context.Context, mu *sync.Mutex) error {
	if err := readSlotError(ctx); err != nil {
		return err
	}
	if mu.TryLock() {
		if err := readSlotError(ctx); err != nil {
			mu.Unlock()
			return err
		}
		return nil
	}
	timer := time.NewTicker(5 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if err := readSlotError(ctx); err != nil {
				return err
			}
			if mu.TryLock() {
				if err := readSlotError(ctx); err != nil {
					mu.Unlock()
					return err
				}
				return nil
			}
		}
	}
}

func readSlotError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Timer delivery can lag behind the monotonic deadline under scheduler
	// pressure. Do not admit a late slot just because Done is not closed yet.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (b *httpController) replay(ctx context.Context, j controllerJob) []ControllerRow {
	if j.action.Scenario != LostResponse {
		return []ControllerRow{{Lane: ScenarioLane, Scenario: j.action.Scenario, Status: "invalid"}}
	}
	budget := j.budget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline))
	}
	result := ReplayLostResponse(ctx, ReplayOptions{Disposable: true, BaseURL: b.o.BaseURL, TargetPlatform: b.o.TargetPlatform, Expected: b.o.Expected, Credential: b.currentCredential(), Image: b.o.FixtureImage, FixtureMarker: b.run, Timeout: min(budget, 10*time.Minute), RequestTimeout: b.o.RequestTimeout, PollInterval: time.Second})
	rows := []ControllerRow{}
	for _, receipt := range result.Receipts {
		status := "healthy"
		if receipt.Verdict != Pass {
			status = "invalid"
		}
		row := ControllerRow{Lane: ScenarioLane, Scenario: LostResponse, Check: receipt.Check, Status: status, HTTP: receipt.UpstreamHTTP, Generation: result.GenerationAfter, Count: uint64(result.HistoryCount), DeploymentID: result.DeploymentID}
		if receipt.Check == ClientLostResponse {
			row.ClientEOF = receipt.ClientEOF
			row.Count = uint64(receipt.DownstreamBytes)
			if !receipt.ClientEOF {
				row.Status = "invalid"
			}
		}
		rows = append(rows, row)
	}
	status := "invalid"
	if result.End == "completed" && result.Converged && len(result.Receipts) == 3 {
		status = "replay_completed"
	} else if result.End == "failed" {
		status = "failed"
	}
	rows = append(rows, ControllerRow{Lane: ScenarioLane, Scenario: LostResponse, Status: status, Fixture: result.FixtureName, Identity: result.AppID, Generation: result.GenerationAfter, Count: uint64(result.HistoryCount), LatencyNS: result.ElapsedNS})
	return rows
}

// Streams remain independent of scenario execution. Raw log bodies are only
// bounded/parsing input, never evidence. Planned run cancellation is not a leak.
func (b *httpController) streams(ctx context.Context, emit func(ControllerRow) error) func() bool {
	return b.streamsMode(ctx, emit, true)
}
func (b *httpController) streamsMode(ctx context.Context, emit func(ControllerRow) error, strict bool) func() bool {
	var wg sync.WaitGroup
	var failed atomic.Bool
	if len(b.apps) < 2 {
		return func() bool { return false }
	}
	client := &http.Client{Transport: b.transport, CheckRedirect: b.client.CheckRedirect}
	for _, app := range b.apps[:2] {
		name := app.app.Name
		identity := app.app.ID
		emitStream := func(row ControllerRow) error { row.Identity = identity; return emit(row) }
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				connectionCtx, stop := context.WithTimeout(ctx, streamRollover)
				bad := b.stream(connectionCtx, client, name, emitStream)
				stop()
				if bad && strict {
					failed.Store(true)
				}
				if ctx.Err() != nil {
					return
				}
				if emitStream(ControllerRow{Lane: StreamLane, Status: "stream_closed"}) != nil {
					return
				}
				timer := time.NewTimer(2 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	return func() bool {
		select {
		case <-done:
			return !failed.Load()
		case <-time.After(3 * time.Second):
			return false
		}
	}
}

func (b *httpController) stream(ctx context.Context, client *http.Client, name string, emit func(ControllerRow) error) bool {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idleExpired atomic.Bool
	idle := time.AfterFunc(30*time.Second, func() { idleExpired.Store(true); cancel() })
	defer idle.Stop()
	r, err := http.NewRequestWithContext(streamCtx, "GET", b.o.BaseURL+"/api/v1/apps/"+name+"/logs/stream?tail=5", nil)
	if err != nil {
		return true
	}
	r.Header.Set("Authorization", "Bearer "+b.currentCredential().value)
	r.Header.Set("Accept", "text/event-stream")
	r.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(r)
	if err != nil {
		if ctx.Err() == nil {
			_ = emit(ControllerRow{Lane: StreamLane, Status: "unavailable"})
		}
		return ctx.Err() == nil
	}
	defer response.Body.Close()
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if (response.StatusCode == 503 || response.StatusCode == 504) && media == "application/json" && response.Header.Get("Content-Encoding") == "" {
		data, err := io.ReadAll(io.LimitReader(response.Body, 4097))
		var body struct {
			Error streamDependencyError `json:"error"`
		}
		status := "invalid_response"
		if err == nil && len(data) <= 4096 && decodeLab(data, &body) == nil && body.Error.valid(false) {
			if response.StatusCode == 503 && (body.Error.Code == "runtime_logs_unavailable" || body.Error.Code == "shutting_down") {
				status = "unavailable"
			} else if response.StatusCode == 504 && body.Error.Code == "runtime_timeout" {
				status = "timeout"
			}
		}
		if ctx.Err() == nil {
			diagnostic := ""
			if status == "invalid_response" {
				diagnostic = "http_dependency_invalid"
			}
			_ = emit(ControllerRow{Lane: StreamLane, Status: status, HTTP: response.StatusCode, Diagnostic: diagnostic})
		}
		return ctx.Err() == nil
	}
	if response.StatusCode != 200 || media != "text/event-stream" || response.Header.Get("Content-Encoding") != "" {
		if ctx.Err() == nil {
			_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", HTTP: response.StatusCode, Diagnostic: "headers_invalid"})
		}
		return ctx.Err() == nil
	}
	if emit(ControllerRow{Lane: StreamLane, Status: "stream_open", HTTP: 200}) != nil {
		return true
	}
	boundedBody := &io.LimitedReader{R: response.Body, N: 64 << 20}
	scanner := bufio.NewScanner(boundedBody)
	scanner.Buffer(make([]byte, 4096), 8192)
	trailing := false
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		trailing = token != nil && atEOF && advance == len(data) && (len(data) == 0 || data[len(data)-1] != '\n')
		return advance, token, err
	})
	var frames, logs, reported uint64
	event, dataSeen, heartbeat := "", false, false
	terminalDiagnostic := ""
	last := time.Now()
	for scanner.Scan() {
		line := scanner.Text()
		valid := true
		diagnostic := "framing_invalid"
		switch {
		case line == ": keepalive" || line == ": connected":
			valid = event == "" && !dataSeen
			heartbeat = true
		case line == "event: log":
			valid = event == "" && !heartbeat
			event = "log"
		case line == "event: error":
			valid = event == "" && !heartbeat
			event = "error"
		case strings.HasPrefix(line, "data:"):
			if event == "error" {
				var dependency streamDependencyError
				decoded := strict([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &dependency) == nil
				valid = !dataSeen && decoded && dependency.valid(true)
				diagnostic = "dependency_event_invalid"
				if !dataSeen && decoded && dependency.Code == "invalid_log_stream" && !dependency.Retryable && uuidText.MatchString(dependency.RequestID) && len(dependency.Message) > 0 && len(dependency.Message) <= 512 {
					valid = true
					terminalDiagnostic = "server_invalid_log_stream"
				}
			} else {
				var entry struct {
					Stream  string `json:"stream"`
					Message string `json:"message"`
				}
				valid = event == "log" && !dataSeen && strict([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &entry) == nil && (entry.Stream == "stdout" || entry.Stream == "stderr")
			}
			dataSeen = true
		case line == "":
			valid = ((event == "log" || event == "error") && dataSeen) || heartbeat
		default:
			valid = false
		}
		if !valid {
			if trailing {
				diagnostic = "trailing_line_invalid"
			}
			_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", Diagnostic: diagnostic})
			return true
		}
		if line == "" {
			if event == "error" {
				if terminalDiagnostic != "" {
					_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", Diagnostic: terminalDiagnostic, HTTP: 200, Count: frames})
					return true
				}
				_ = emit(ControllerRow{Lane: StreamLane, Status: "unavailable", HTTP: 200, Count: frames})
				return true
			}
			frames++
			if event == "log" {
				logs++
			}
			idle.Reset(30 * time.Second)
			event, dataSeen, heartbeat = "", false, false
		}
		// Only new log events are progress, not a comment that keeps the stream open.
		if logs > reported && (reported == 0 || time.Since(last) >= 5*time.Second) {
			if emit(ControllerRow{Lane: StreamLane, Status: "stream_frames", Count: logs}) != nil {
				return true
			}
			last, reported = time.Now(), logs
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) || boundedBody.N == 0 {
		_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", Count: frames, Diagnostic: "body_limit"})
		return true
	}
	if terminalDiagnostic != "" {
		_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", Diagnostic: "event_incomplete", HTTP: 200, Count: frames})
		return true
	}
	if ctx.Err() != nil {
		return frames == 0
	}
	// A clean end between the lines of an event is not an outage.
	if scanner.Err() == nil && (event != "" || dataSeen) && !idleExpired.Load() {
		_ = emit(ControllerRow{Lane: StreamLane, Status: "invalid_response", Diagnostic: "event_incomplete", HTTP: 200, Count: frames})
		return true
	}
	status := "unavailable"
	if idleExpired.Load() {
		status = "timeout"
	}
	_ = emit(ControllerRow{Lane: StreamLane, Status: status, Count: frames})
	return true
}

func validStreamDiagnostic(s string) bool {
	switch s {
	case "http_dependency_invalid", "headers_invalid", "framing_invalid", "dependency_event_invalid", "server_invalid_log_stream", "trailing_line_invalid", "body_limit", "event_incomplete":
		return true
	}
	return false
}

// Parse only shipped retryable dependency errors. Payloads stay private parser
// input; unknown/invalid framing and nonretryable errors remain hard failures.
type streamDependencyError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	Retryable bool   `json:"retryable"`
}

func (e streamDependencyError) valid(sse bool) bool {
	if !e.Retryable || !uuidText.MatchString(e.RequestID) || len(e.Message) == 0 || len(e.Message) > 512 {
		return false
	}
	if sse {
		return e.Code == "log_stream_unavailable"
	}
	return e.Code == "runtime_logs_unavailable" || e.Code == "shutting_down" || e.Code == "runtime_timeout"
}
