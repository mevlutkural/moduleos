package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type controllerFixtureAPI struct {
	mu               sync.Mutex
	apps             map[string]replayApp
	mode             string
	project          string
	creates, deletes int
	streams          atomic.Int64
	replay           replayFixture
}

func (f *controllerFixtureAPI) handle(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/v1/apps") && !strings.HasPrefix(r.URL.Path, "/api/v1/projects") {
		healthyHandler(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("k", 64) {
		w.WriteHeader(401)
		return
	}
	if strings.Contains(r.URL.Path, "/genesis-replay-") {
		f.replay.handle(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/logs/stream") {
		f.streams.Add(1)
		media := "text/event-stream"
		if f.mode == "bad_stream" {
			media = "application/json"
		}
		w.Header().Set("Content-Type", media)
		body := "event: log\ndata: {\"stream\":\"stdout\",\"message\":\"private-log-never-emit\"}\n\n"
		if f.mode == "malformed_stream" {
			body = "event: log\ndata: not-json\n\n"
		}
		if f.mode == "oversize_stream" {
			body = strings.Repeat("x", 9000) + "\n"
		}
		fmt.Fprint(w, ": connected\n\n"+body)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "DELETE" {
		f.deletes++
		w.WriteHeader(500)
		return
	}
	if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/projects/") {
		if f.mode == "collision" {
			fmt.Fprint(w, `{"id":"foreign"}`)
		} else {
			w.WriteHeader(404)
		}
		return
	}
	if r.Method == "POST" && r.URL.Path == "/api/v1/projects" {
		var body struct{ Slug string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.project = body.Slug
		f.creates++
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"id":%q,"slug":%q}`, fixtureUUID, f.project)
		return
	}
	if r.Method == "POST" && r.URL.Path == "/api/v1/apps" {
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Name, Image, Project_slug string
			Replicas                  int
			Expose                    bool
			Env                       map[string]string `json:"env_vars"`
		}
		_ = json.Unmarshal(body, &in)
		if strings.HasPrefix(in.Name, "genesis-replay-") {
			if in.Env["OPS_MARKER"] != strings.TrimSuffix(f.project, "-p0") || in.Env["OPS_CRASH"] != "0" {
				w.WriteHeader(422)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			f.replay.handle(w, r)
			return
		}
		if in.Replicas != 1 || in.Expose || in.Project_slug != f.project || in.Env["OPS_CRASH"] != "0" {
			w.WriteHeader(422)
			return
		}
		a := replayApp{ID: fmt.Sprintf("20000000-0000-4000-8000-%012d", len(f.apps)+10), ProjectID: fixtureUUID, Name: in.Name, Image: in.Image, ObservedImage: in.Image, DesiredGeneration: 1, ObservedGeneration: 1, ObservedState: "running", DesiredRunState: "running", Replicas: 1}
		if f.apps == nil {
			f.apps = map[string]replayApp{}
		}
		f.apps[in.Name] = a
		f.creates++
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(a)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/v1/apps/")
	name = strings.TrimSuffix(name, "/scale")
	a, ok := f.apps[name]
	if !ok {
		w.WriteHeader(404)
		return
	}
	if r.Method == "GET" {
		if f.mode == "hang_read" {
			<-r.Context().Done()
			return
		}
		if f.mode == "large_body" {
			fmt.Fprint(w, strings.Repeat("x", 65537))
			return
		}
		if f.mode == "wrong_identity" {
			a.ID = deploymentUUID
		}
		w.Header().Set("ETag", fmt.Sprintf(`"app:%s:%d"`, a.ID, a.DesiredGeneration))
		_ = json.NewEncoder(w).Encode(a)
		return
	}
	if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/scale") {
		if r.Header.Get("If-Match") != fmt.Sprintf(`"app:%s:%d"`, a.ID, a.DesiredGeneration) {
			w.WriteHeader(412)
			return
		}
		var body struct{ Replicas int }
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.DesiredGeneration++
		a.ObservedGeneration = a.DesiredGeneration
		a.Replicas = body.Replicas
		f.apps[name] = a
		if f.mode == "lost_scale_ack" {
			connection, _, _ := w.(http.Hijacker).Hijack()
			_ = connection.Close()
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"app:%s:%d"`, a.ID, a.DesiredGeneration))
		w.WriteHeader(202)
		generation := a.DesiredGeneration
		if f.mode == "bad_mutation" {
			generation++
		}
		fmt.Fprintf(w, `{"operation":"scale","resource":%q,"status":"accepted","generation":%d}`, name, generation)
		return
	}
	w.WriteHeader(404)
}

func TestHTTPControllerRealRequestsFixtureScopeMutationAndReplay(t *testing.T) {
	f := &controllerFixtureAPI{}
	s := httptest.NewServer(http.HandlerFunc(f.handle))
	defer s.Close()
	o := controllerTestOptions()
	o.BaseURL = s.URL
	o.RequestTimeout = time.Second
	b := newHTTPController(o)
	defer b.close()
	var evidence bytes.Buffer
	var mu sync.Mutex
	var opened, framed atomic.Int64
	emit := func(r ControllerRow) error {
		mu.Lock()
		defer mu.Unlock()
		if r.Status == "stream_open" {
			opened.Add(1)
		}
		if r.Status == "stream_frames" {
			framed.Add(1)
		}
		if !validControllerRow(r) {
			t.Error("invalid emitted row")
		}
		return json.NewEncoder(&evidence).Encode(r)
	}
	if err := b.prepare(context.Background(), "genesis-aaaaaaaaaaaaaaaa", emit); err != nil {
		t.Fatal(err)
	}
	for _, lane := range []ControllerLane{ReadLane, MutationLane, ReadLane, ProbeLane} {
		j := controllerJob{lane: lane, slot: 1}
		rows := b.execute(context.Background(), j)
		if !validControllerJobRows(j, rows) {
			t.Fatal("invalid live job rows", rows)
		}
		for _, r := range rows {
			if r.Status != "healthy" && r.Status != "mutation_accepted" {
				t.Fatal("live backend failure", r)
			}
			_ = emit(r)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := b.streams(ctx, emit)
	until := time.Now().Add(time.Second)
	for (opened.Load() != 2 || framed.Load() != 2) && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if opened.Load() != 2 || framed.Load() != 2 {
		cancel()
		t.Fatal("two sustained streams not opened")
	}
	cancel()
	if !done() {
		t.Fatal("stream cancellation failed")
	}
	checks := RequiredChecks()[LostResponse]
	rows := b.execute(context.Background(), controllerJob{lane: ScenarioLane, budget: time.Second, action: ScheduledAction{Scenario: LostResponse, Checks: checks}})
	if len(rows) != 4 || rows[3].Status != "replay_completed" {
		t.Fatal("real local relay integration failed", rows)
	}
	for _, r := range rows {
		_ = emit(r)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, secret := range []string{strings.Repeat("k", 64), s.URL, o.FixtureImage, "private-log-never-emit"} {
		if bytes.Contains(evidence.Bytes(), []byte(secret)) {
			t.Fatal("raw secret/body/reference leaked")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes != 0 || f.creates != 3 {
		t.Fatal("unexpected fixture mutation scope")
	}
}

func TestHTTPControllerCollisionAndIdentityRefusal(t *testing.T) {
	f := &controllerFixtureAPI{mode: "collision"}
	s := httptest.NewServer(http.HandlerFunc(f.handle))
	defer s.Close()
	o := controllerTestOptions()
	o.BaseURL = s.URL
	b := newHTTPController(o)
	defer b.close()
	if b.prepare(context.Background(), "genesis-aaaaaaaaaaaaaaaa", func(ControllerRow) error { return nil }) == nil || f.creates != 0 {
		t.Fatal("foreign project adopted")
	}
	f.mu.Lock()
	f.mode = ""
	f.mu.Unlock()
	if err := b.prepare(context.Background(), "genesis-bbbbbbbbbbbbbbbb", func(ControllerRow) error { return nil }); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.mode = "wrong_identity"
	f.mu.Unlock()
	rows := b.execute(context.Background(), controllerJob{lane: ReadLane, slot: 1})
	if rows[0].Status != "identity_mismatch" {
		t.Fatal("wrong incarnation accepted")
	}
}

func TestHTTPControllerUnknownMutationEffectDoesNotBecomeFalseIdentityFailure(t *testing.T) {
	f := &controllerFixtureAPI{}
	server := httptest.NewServer(http.HandlerFunc(f.handle))
	defer server.Close()
	o := controllerTestOptions()
	o.BaseURL = server.URL
	b := newHTTPController(o)
	defer b.close()
	if err := b.prepare(context.Background(), "genesis-aaaaaaaaaaaaaaaa", func(ControllerRow) error { return nil }); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.mode = "lost_scale_ack"
	f.mu.Unlock()
	rows := b.execute(context.Background(), controllerJob{lane: MutationLane, slot: 1})
	if len(rows) != 1 || rows[0].Status != "unavailable" {
		t.Fatal("lost response not recorded", rows)
	}
	for _, lane := range []ControllerLane{ReadLane, MutationLane} {
		rows = b.execute(context.Background(), controllerJob{lane: lane, slot: 1})
		if len(rows) != 1 || rows[0].Status != "invalid" {
			t.Fatal("unknown write treated as observed product mismatch", rows)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.apps[b.apps[0].app.Name].DesiredGeneration != 2 || f.deletes != 0 {
		t.Fatal("unwitnessed effect repeated/cleaned up")
	}
}

func TestHTTPControllerLateFirstConvergenceObservationFailsClosed(t *testing.T) {
	f := &controllerFixtureAPI{}
	server := httptest.NewServer(http.HandlerFunc(f.handle))
	defer server.Close()
	o := controllerTestOptions()
	o.BaseURL = server.URL
	b := newHTTPController(o)
	defer b.close()
	if err := b.prepare(context.Background(), "genesis-aaaaaaaaaaaaaaaa", func(ControllerRow) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// The current response is already healthy, but no observation witnessed it
	// before the acknowledgement's convergence deadline. Do not infer history.
	b.apps[0].changed = time.Now().Add(-121 * time.Second)
	rows := b.execute(context.Background(), controllerJob{lane: ReadLane, slot: 1})
	if len(rows) != 1 || rows[0].Status != "invalid" || b.apps[0].changed.IsZero() {
		t.Fatal("late health was turned into an on-time convergence proof", rows)
	}
}

func TestSSEDependencyErrorsAreTypedButMalformedResponsesStayHard(t *testing.T) {
	dependency := func(code string, retry bool) string {
		data, _ := json.Marshal(streamDependencyError{Code: code, Message: "private-parser-input", RequestID: fixtureUUID, Retryable: retry})
		return string(data)
	}
	for _, tc := range []struct {
		name, media, body, want string
		code                    int
	}{
		{"http_dependency", "application/json", `{"error":` + dependency("runtime_logs_unavailable", true) + `}`, "unavailable", 503},
		{"http_shutdown", "application/json", `{"error":` + dependency("shutting_down", true) + `}`, "unavailable", 503},
		{"http_timeout", "application/json", `{"error":` + dependency("runtime_timeout", true) + `}`, "timeout", 504},
		{"http_wrong_code", "application/json", `{"error":` + dependency("invalid_log_stream", true) + `}`, "invalid_response", 503},
		{"http_not_retryable", "application/json", `{"error":` + dependency("runtime_logs_unavailable", false) + `}`, "invalid_response", 503},
		{"http_case_alias", "application/json", `{"error":` + strings.TrimSuffix(dependency("runtime_logs_unavailable", false), "}") + `,"Retryable":true}}`, "invalid_response", 503},
		{"http_missing_inner_field", "application/json", `{"error":{"code":"runtime_logs_unavailable","request_id":"` + fixtureUUID + `","retryable":true}}`, "invalid_response", 503},
		{"http_html", "text/html", "<html>private-parser-input</html>", "invalid_response", 503},
		{"sse_dependency", "text/event-stream", "event: error\ndata: " + dependency("log_stream_unavailable", true) + "\n\n", "unavailable", 200},
		{"sse_nonretryable", "text/event-stream", "event: error\ndata: " + dependency("log_stream_unavailable", false) + "\n\n", "invalid_response", 200},
		{"sse_invalid_log", "text/event-stream", "event: error\ndata: " + dependency("invalid_log_stream", false) + "\n\n", "invalid_response", 200},
		{"sse_bad_json", "text/event-stream", "event: error\ndata: {\n\n", "invalid_response", 200},
		{"sse_oversized_error", "text/event-stream", "event: error\ndata: " + strings.Repeat("x", 8193) + "\n\n", "invalid_response", 200},
		{"sse_oversized_log", "text/event-stream", "event: log\ndata: " + strings.Repeat("x", 8193) + "\n\n", "invalid_response", 200},
		{"sse_unknown_fields", "text/event-stream", "event: error\ndata: " + strings.TrimSuffix(dependency("log_stream_unavailable", true), "}") + `,"extra":"private-parser-input"}` + "\n\n", "invalid_response", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			o := controllerTestOptions()
			o.BaseURL = server.URL
			b := newHTTPController(o)
			defer b.close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var rows []ControllerRow
			b.stream(ctx, b.client, "owned-fixture", func(r ControllerRow) error { rows = append(rows, r); return nil })
			if len(rows) == 0 || rows[len(rows)-1].Status != tc.want {
				t.Fatal("dependency/malformed distinction lost", rows)
			}
			encoded, _ := json.Marshal(rows)
			if strings.Contains(string(encoded), "private-parser-input") || strings.Contains(string(encoded), fixtureUUID) {
				t.Fatal("dependency parser input leaked")
			}
		})
	}
}

func TestSSEShippedNonretryableErrorAndTruncatedLineStayFailuresWithSafeCategories(t *testing.T) {
	// Exact framing and DTO fields from handler.writeSSEError. A severed
	// Docker multiplex frame can cause this COMPLETE nonretryable server event;
	// it is not the same thing as a transport-truncated SSE line.
	payload := `{"code":"invalid_log_stream","message":"runtime log stream is invalid","request_id":"` + fixtureUUID + `","retryable":false}`
	for _, tc := range []struct{ body, diagnostic string }{
		{"event: error\ndata: " + payload + "\n\n", "server_invalid_log_stream"},
		{"event: error\ndata: " + payload + "\n", "event_incomplete"},
		{": connected\n\nevent: error\ndata: " + payload + "\n\n", "server_invalid_log_stream"},
		{"event: error\ndata: " + payload[:len(payload)-6], "trailing_line_invalid"},
		{"event: error\ndata: {\n\n", "dependency_event_invalid"},
		{"event: er", "trailing_line_invalid"},
		{"event: log\n", "event_incomplete"},
		{"event: log\ndata: {\"stream\":\"stdout\",\"message\":\"x\"}\n", "event_incomplete"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(w, tc.body)
		}))
		o := controllerTestOptions()
		o.BaseURL = server.URL
		b := newHTTPController(o)
		var rows []ControllerRow
		b.stream(context.Background(), b.client, "owned-fixture", func(r ControllerRow) error { rows = append(rows, r); return nil })
		b.close()
		server.Close()
		if len(rows) == 0 {
			t.Fatal("no stream outcome")
		}
		last := rows[len(rows)-1]
		if last.Status != "invalid_response" || last.Diagnostic != tc.diagnostic || !validControllerRow(last) {
			t.Fatal("server error/truncation softened or misdiagnosed", last)
		}
		data, _ := json.Marshal(rows)
		if bytes.Contains(data, []byte(fixtureUUID)) || bytes.Contains(data, []byte("runtime log stream is invalid")) {
			t.Fatal("raw stream parser input leaked")
		}
		m := newCampaignMetrics(ControllerFullRehearsal, false)
		m.observe(CampaignEvent{Type: "started"})
		m.observe(CampaignEvent{Type: "sample", Sample: &last})
		if !m.hardFailure {
			t.Fatal("categorical diagnostic bypasses failure")
		}
	}
}

type sseRoundTripper func(*http.Request) (*http.Response, error)

func (f sseRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cancelAfterSSEData struct {
	data   *bytes.Reader
	cancel context.CancelFunc
}

func (r *cancelAfterSSEData) Read(p []byte) (int, error) {
	n, err := r.data.Read(p)
	if n == 0 && err == io.EOF {
		r.cancel()
		return 0, context.Canceled
	}
	return n, err
}
func (*cancelAfterSSEData) Close() error { return nil }
func TestRecognizedNonretryableSSEEvidenceSurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := `event: error` + "\n" + `data: {"code":"invalid_log_stream","message":"invalid","request_id":"` + fixtureUUID + `","retryable":false}` + "\n"
	client := &http.Client{Transport: sseRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: &cancelAfterSSEData{bytes.NewReader([]byte(data)), cancel}}, nil
	})}
	b := newHTTPController(controllerTestOptions())
	defer b.close()
	var rows []ControllerRow
	b.stream(ctx, client, "owned-fixture", func(r ControllerRow) error { rows = append(rows, r); return nil })
	if len(rows) == 0 || rows[len(rows)-1].Status != "invalid_response" || rows[len(rows)-1].Diagnostic != "event_incomplete" {
		t.Fatal("known hard SSE evidence lost on cancel", rows)
	}
}

func TestHTTPControllerMalformedMutationBodiesAndStreams(t *testing.T) {
	for _, mode := range []string{"bad_mutation", "large_body", "hang_read", "bad_stream", "malformed_stream", "oversize_stream"} {
		t.Run(mode, func(t *testing.T) {
			f := &controllerFixtureAPI{}
			s := httptest.NewServer(http.HandlerFunc(f.handle))
			defer s.Close()
			o := controllerTestOptions()
			o.BaseURL = s.URL
			b := newHTTPController(o)
			defer b.close()
			if err := b.prepare(context.Background(), "genesis-aaaaaaaaaaaaaaaa", func(ControllerRow) error { return nil }); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.mode = mode
			f.mu.Unlock()
			if mode == "hang_read" {
				b.o.RequestTimeout = 20 * time.Millisecond
			}
			if strings.HasSuffix(mode, "stream") {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				client := &http.Client{Transport: b.transport, CheckRedirect: b.client.CheckRedirect}
				var rows []ControllerRow
				if !b.stream(ctx, client, b.apps[0].app.Name, func(r ControllerRow) error { rows = append(rows, r); return nil }) || len(rows) == 0 {
					t.Fatal("broken SSE accepted")
				}
				for _, r := range rows {
					if !validControllerRow(r) {
						t.Fatal("unsafe stream error")
					}
				}
			} else {
				lane := ReadLane
				expected := "unavailable"
				if mode == "large_body" {
					expected = "invalid_response"
				}
				if mode == "hang_read" {
					expected = "timeout"
				}
				if mode == "bad_mutation" {
					lane = MutationLane
					expected = "failed"
				}
				rows := b.execute(context.Background(), controllerJob{lane: lane, slot: 1})
				if len(rows) != 1 || rows[0].Status != expected {
					t.Fatal("bad API state concealed", rows)
				}
			}
		})
	}
}
