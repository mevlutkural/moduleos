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
	"sync/atomic"
	"testing"
	"time"
)

func observerOptions(base string) ObserverOptions {
	return ObserverOptions{BaseURL: base, TargetPlatform: LinuxARM64,
		Expected: ExpectedBuild{Version: "dev", Commit: strings.Repeat("a", 40), BuildDate: "2026-11-30T00:00:00Z"},
		Duration: 150 * time.Millisecond, Interval: time.Second, RequestTimeout: 100 * time.Millisecond}
}

func healthyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v1/live":
		fmt.Fprint(w, `{"status":"live"}`)
	case "/api/v1/ready":
		fmt.Fprint(w, `{"status":"ready","components":{"database":"ready","docker":"ready","swarm":"ready","ingress":"not_required"}}`)
	case "/api/v1/version":
		_ = json.NewEncoder(w).Encode(observerOptions("").Expected)
	default:
		w.WriteHeader(404)
	}
}

func sampleRows(t *testing.T, data []byte) []ObserverSample {
	t.Helper()
	var rows []ObserverSample
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &header) != nil {
			t.Fatal("invalid JSONL")
		}
		if header.Type == "sample" {
			var row ObserverSample
			if json.Unmarshal(line, &row) != nil {
				t.Fatal("invalid sample")
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func TestObserverHealthyAndMonotonicRehearsal(t *testing.T) {
	var unexpected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			unexpected.Store(true)
		}
		healthyHandler(w, r)
	}))
	defer server.Close()
	var output bytes.Buffer
	o := observerOptions(server.URL)
	start := time.Now()
	summary, err := Observe(context.Background(), o, &output)
	if err != nil || summary.End != ObserverCompleted || summary.Outcome != "rehearsal" || summary.Qualification != NotQualified || summary.Counts[Healthy] != 3 || unexpected.Load() || time.Since(start) < o.Duration {
		t.Fatalf("unexpected rehearsal: %+v %v", summary, err)
	}
	rows := sampleRows(t, output.Bytes())
	if len(rows) != 3 || summary.RecordedSamples != summary.PlannedSamples {
		t.Fatal("samples missing")
	}
	var elapsed int64
	for i, row := range rows {
		if row.Sequence != uint64(i+1) || row.ElapsedNS < elapsed || row.LatencyNS < 0 || row.LagNS < 0 || row.ScheduledNS != 0 || row.Schema != ObserverVersion || row.HTTPStatus != 200 {
			t.Fatal("invalid numeric sample", row)
		}
		elapsed = row.ElapsedNS
	}
	if bytes.Contains(output.Bytes(), []byte(server.URL)) || bytes.Contains(output.Bytes(), []byte("/api/v1/")) {
		t.Fatal("target path/address leaked")
	}
	// Observer numeric rows cannot impersonate the scenario receipt stream.
	m, _ := fixture(t)
	a, _ := encode(t, m, nil)
	if Verify(bytes.NewReader(a), bytes.NewReader(output.Bytes())).Outcome != InvalidEvidence {
		t.Fatal("rehearsal mistaken for scenario evidence")
	}
}

func TestObserverRejectsUnsafeConfigurationBeforeNetwork(t *testing.T) {
	for _, base := range []string{"", "https://127.0.0.1:80", "http://localhost:80", "http://127.0.0.2:80", "http://0.0.0.0:80", "http://example.com:80", "http://127.0.0.1", "http://user:private@127.0.0.1:80", "http://127.0.0.1:80/private", "http://127.0.0.1:80?", "http://127.0.0.1:80#private", "http://127.0.0.1:080", "http://127.0.0.1:0", "http://[::1%25lo]:80", "http://127.0.0.1:80/%2f", "http://127.0.0.1:80/\n"} {
		o := observerOptions(base)
		var output bytes.Buffer
		if _, err := Observe(context.Background(), o, &output); err != ErrObserverConfiguration || output.Len() != 0 {
			t.Fatal("unsafe base accepted", base)
		}
	}
	for _, base := range []string{"http://127.0.0.1:8080", "http://[::1]:8080/"} {
		if _, err := ObserverBase(base); err != nil {
			t.Fatal("literal loopback rejected")
		}
	}
	for _, mutate := range []func(*ObserverOptions){
		func(o *ObserverOptions) { o.TargetPlatform = "unknown" }, func(o *ObserverOptions) { o.Expected.Commit = "unknown" },
		func(o *ObserverOptions) { o.Expected.Version = "private/path" }, func(o *ObserverOptions) { o.Expected.BuildDate = "unknown" },
		func(o *ObserverOptions) { o.Duration = 0 }, func(o *ObserverOptions) { o.Duration = 24 * time.Hour },
		func(o *ObserverOptions) { o.Interval = 0 }, func(o *ObserverOptions) { o.Duration = time.Hour; o.Interval = time.Millisecond },
		func(o *ObserverOptions) { o.RequestTimeout = 0 }, func(o *ObserverOptions) { o.RequestTimeout = 11 * time.Second },
	} {
		o := observerOptions("http://127.0.0.1:1")
		mutate(&o)
		if _, err := Observe(context.Background(), o, io.Discard); err != ErrObserverConfiguration {
			t.Fatal("invalid option accepted")
		}
	}
}

func TestObserverResponseFailuresAreRecordedAndRedacted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status ProbeStatus
		handle http.HandlerFunc
	}{
		{"failure-route", InvalidResponse, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }},
		{"invalid-json", InvalidResponse, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `private-body-not-json`)
		}},
		{"wrong-content-type", InvalidResponse, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"live"}`) }},
		{"huge-body", InvalidResponse, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, strings.Repeat("x", MaxObserverBody+20))
		}},
		{"duplicate-json", InvalidResponse, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"live","status":"private"}`)
		}},
		{"drop", Unavailable, func(w http.ResponseWriter, r *http.Request) { c, _, _ := w.(http.Hijacker).Hijack(); _ = c.Close() }},
		{"partial-body", Unavailable, func(w http.ResponseWriter, r *http.Request) {
			c, _, _ := w.(http.Hijacker).Hijack()
			fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: application/json\r\n\r\n{}")
			_ = c.Close()
		}},
		{"wrong-identity", IdentityMismatch, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			wrong := observerOptions("").Expected
			wrong.Commit = "private-wrong-identity"
			_ = json.NewEncoder(w).Encode(wrong)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (tc.status == IdentityMismatch && r.URL.Path == "/api/v1/version") || (tc.status != IdentityMismatch && r.URL.Path == "/api/v1/live") {
					tc.handle(w, r)
					return
				}
				healthyHandler(w, r)
			}))
			defer server.Close()
			var output bytes.Buffer
			o := observerOptions(server.URL)
			s, err := Observe(context.Background(), o, &output)
			if err != nil || s.End != ObservationFailures || s.Counts[tc.status] != 1 {
				t.Fatalf("failure omitted: %+v %v", s, err)
			}
			if bytes.Contains(output.Bytes(), []byte("private")) || bytes.Contains(output.Bytes(), []byte(server.URL)) {
				t.Fatal("raw body/error leaked")
			}
		})
	}
}

func TestObserverRefusesRedirectsAndEnvironmentProxies(t *testing.T) {
	var visited atomic.Int64
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { visited.Add(1); healthyHandler(w, r) }))
	defer trap.Close()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, trap.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/live" {
			http.Redirect(w, r, trap.URL+"/private-location", http.StatusFound)
			return
		}
		healthyHandler(w, r)
	}))
	defer server.Close()
	var output bytes.Buffer
	s, err := Observe(context.Background(), observerOptions(server.URL), &output)
	if err != nil || visited.Load() != 0 || s.Counts[InvalidResponse] != 1 || s.Counts[Healthy] != 2 {
		t.Fatal("redirect/proxy contacted", s, err)
	}
	if bytes.Contains(output.Bytes(), []byte("private-location")) {
		t.Fatal("Location leaked")
	}
}

func TestObserverTimeoutGapsAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	o := observerOptions(server.URL)
	o.Duration = 120 * time.Millisecond
	o.Interval = 5 * time.Millisecond
	o.RequestTimeout = 20 * time.Millisecond
	var output bytes.Buffer
	start := time.Now()
	s, err := Observe(context.Background(), o, &output)
	if err != nil || s.Counts[TimedOut] == 0 || s.Counts[ScheduleGap] == 0 || s.RecordedSamples != s.PlannedSamples || time.Since(start) > time.Second {
		t.Fatal("timeout/gaps not bounded", s, err)
	}
	var total uint64
	for _, count := range s.Counts {
		total += count
	}
	if total != s.RecordedSamples {
		t.Fatal("sample accounting mismatch")
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.Duration = time.Second
	o.Interval = time.Second
	o.RequestTimeout = 250 * time.Millisecond // parent cancellation must win, not tie the request deadline
	time.AfterFunc(20*time.Millisecond, cancel)
	output.Reset()
	s, err = Observe(ctx, o, &output)
	if err != nil || s.End != ObserverCancelled || s.Counts[ProbeCancelled] != 1 || s.RecordedSamples >= s.PlannedSamples {
		t.Fatal("cancellation hidden", s, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	output.Reset()
	s, err = Observe(ctx, o, &output)
	if err != nil || s.End != ObserverCancelled || s.RecordedSamples != 0 {
		t.Fatal("already-cancelled observer made requests")
	}
}

func TestObserverTypedReadinessAndWrongBuildFields(t *testing.T) {
	ready := []byte(`{"status":"not_ready","code":"docker_unavailable","components":{"database":"ready","docker":"unavailable","swarm":"not_checked","ingress":"not_checked"}}`)
	if validateProbe(ReadyProbe, 503, "application/json", "", ready, ExpectedBuild{}) != NotReady {
		t.Fatal("typed readiness lost")
	}
	if validateProbe(ReadyProbe, 503, "text/plain", "", []byte("private-error"), ExpectedBuild{}) != Unavailable {
		t.Fatal("server failure omitted")
	}
	for _, field := range []string{"version", "commit", "build_date"} {
		build := observerOptions("").Expected
		switch field {
		case "version":
			build.Version = "wrong"
		case "commit":
			build.Commit = strings.Repeat("b", 40)
		case "build_date":
			build.BuildDate = "2026-12-01T00:00:00Z"
		}
		body, _ := json.Marshal(build)
		if validateProbe(VersionProbe, 200, "application/json", "", body, observerOptions("").Expected) != IdentityMismatch {
			t.Fatal("build field mismatch ignored", field)
		}
	}
	if validateProbe(LiveProbe, 200, "application/json", "gzip", []byte(`{"status":"live"}`), ExpectedBuild{}) != InvalidResponse {
		t.Fatal("compression accepted")
	}
}

func TestObserverBodyDeadlineAndHeaderBound(t *testing.T) {
	for _, bodyDeadline := range []bool{true, false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/live" {
				healthyHandler(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if bodyDeadline {
				w.WriteHeader(200)
				fmt.Fprint(w, `{"status":`)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			} else {
				w.Header().Set("X-Large", strings.Repeat("x", 9<<10))
				fmt.Fprint(w, `{"status":"live"}`)
			}
		}))
		o := observerOptions(server.URL)
		o.RequestTimeout = 20 * time.Millisecond
		var output bytes.Buffer
		start := time.Now()
		s, err := Observe(context.Background(), o, &output)
		server.Close()
		want := Unavailable
		if bodyDeadline {
			want = TimedOut
		}
		if err != nil || s.Counts[want] != 1 || s.End != ObservationFailures || time.Since(start) > time.Second {
			t.Fatal("response bound failed", bodyDeadline, s, err)
		}
	}
}

type failingObserverWriter struct{}

func (failingObserverWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("private-writer-error") }

func TestObserverOutputFailureIsSafe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(healthyHandler))
	defer server.Close()
	s, err := Observe(context.Background(), observerOptions(server.URL), failingObserverWriter{})
	if err != ErrObserverOutput || s.End != ObserverOutputFailed || strings.Contains(err.Error(), "private") {
		t.Fatal("output failure hidden/leaked", s, err)
	}
}
