package genesis

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFastSchedulePreservesBurstsBudgetsAndSteadyWindows(t *testing.T) {
	b := &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}
	clock := &campaignVirtualClock{at: time.Now()}
	o := ControllerOptions{Mode: ControllerFastRehearsal, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
	r := runCampaignWorkers(context.Background(), o, b, io.Discard, clock, func(f func()) { f() })
	if r.End != "fast_rehearsal_completed" || len(b.scenarios) != 17 || r.ScheduledDurationNS != int64(2*fastSteady+17*fastSettle) {
		t.Fatalf("unexpected fast schedule: %+v", r)
	}
	for i, slot := range CampaignSchedule() {
		if b.scenarios[i] != slot.Scenario {
			t.Fatal("scenario order changed")
		}
	}
	m := newCampaignMetrics(ControllerFastRehearsal, false)
	m.canaries = true
	m.observe(CampaignEvent{Type: "started"})
	m.observe(CampaignEvent{Type: "scenario_finished", Scenario: BaselineLate, ElapsedNS: r.ScheduledDurationNS - int64(fastSteady+fastSettle)})
	m.observe(CampaignEvent{Type: "fast_steady", ElapsedNS: r.ScheduledDurationNS - int64(fastSteady+fastSettle), ScheduledNS: r.ScheduledDurationNS})
	d := m.duration
	want := int64(d/time.Second + 4800 + 6*((d+5*time.Second-1)/(5*time.Second)) + (d-1)/time.Minute)
	if m.invalid || m.expected() != want || m.interval(ReadLane, int64(d-fastSteady)) != 200*time.Millisecond || m.interval(ReadLane, int64(fastSteady)) != time.Second {
		t.Fatalf("unexpected fast metric schedule: %v %d %d", m.invalid, m.expected(), want)
	}
}

type gateAbortBackend struct{ *campaignTestBackend }

func (*gateAbortBackend) progress(elapsed int64) CampaignProgress {
	return CampaignProgress{ElapsedNS: elapsed, Irrecoverable: "campaign_normal_availability_failed"}
}
func TestPrefixFailureStopsScheduleAndRunsCleanup(t *testing.T) {
	for _, mode := range []ControllerMode{ControllerCampaign, ControllerFullRehearsal, ControllerFastRehearsal} {
		t.Run(string(mode), func(t *testing.T) {
			b := &gateAbortBackend{&campaignTestBackend{ready: CampaignReadiness{End: "ready"}}}
			clock := &campaignVirtualClock{at: time.Now()}
			o := ControllerOptions{Mode: mode, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
			r := runCampaignWorkers(context.Background(), o, b, io.Discard, clock, func(f func()) { f() })
			if r.End != "prefix_gate_failed" || r.FailureReason != "campaign_normal_availability_failed" || b.cleaned != 1 || b.evaluated != 0 || len(r.CompletedScenarios) > 1 {
				t.Fatalf("prefix stopped incorrectly: %+v", r)
			}
		})
	}
}

type campaignProgressRecorder struct {
	io.Writer
	backend *campaignTestBackend
	first   CampaignProgress
}

func (w *campaignProgressRecorder) CampaignProgress(p CampaignProgress) error {
	if w.backend.cleaned == 0 && w.first.Failure == "" && p.Failure != "" {
		w.first = p
	}
	return nil
}

func TestFastFailureSignalsPeerBeforeCleanup(t *testing.T) {
	b := &campaignTestBackend{ready: CampaignReadiness{End: "ready"}, mode: "scenario_identity"}
	out := &campaignProgressRecorder{Writer: io.Discard, backend: b}
	clock := &campaignVirtualClock{at: time.Now()}
	o := ControllerOptions{Mode: ControllerFastRehearsal, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
	r := runCampaignWorkers(context.Background(), o, b, out, clock, func(f func()) { f() })
	if r.End != "assertion_failed" || out.first.Failure != "api_identity" || b.cleaned != 1 {
		t.Fatalf("failure was not published before cleanup: end=%s progress=%+v cleanup=%d", r.End, out.first, b.cleaned)
	}
}

func TestGatePrefixReportsExactLatencyOnlyWhenImpossible(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	m := newCampaignMetrics(ControllerFastRehearsal, false)
	m.canaries = true
	m.started = true
	end := 2*fastSteady + 17*time.Second
	m.observe(CampaignEvent{Type: "scenario_finished", Scenario: BaselineLate, ElapsedNS: int64(end - fastSteady - time.Second)})
	m.observe(CampaignEvent{Type: "fast_steady", ScheduledNS: int64(end), ElapsedNS: int64(end - fastSteady - time.Second)})
	for i := 0; i < 100; i++ {
		at := int64(time.Duration(i) * 200 * time.Millisecond)
		m.observe(CampaignEvent{Type: "sample", ElapsedNS: at, ScheduledNS: at, Sample: &ControllerRow{
			Lane: ReadLane, Status: "healthy", LatencyNS: int64(264 * time.Millisecond), MaintenanceCapturedNS: at,
		}})
	}
	if p := m.progress(int64(end - fastSteady)); p.ReadP95NS != int64(264*time.Millisecond) || p.Irrecoverable != "" {
		t.Fatal(p)
	}
	for i := 100; i < 400; i++ {
		at := int64(time.Duration(i) * 200 * time.Millisecond)
		m.observe(CampaignEvent{Type: "sample", ElapsedNS: at, ScheduledNS: at, Sample: &ControllerRow{
			Lane: ReadLane, Status: "healthy", LatencyNS: int64(264 * time.Millisecond), MaintenanceCapturedNS: at,
		}})
	}
	if p := m.progress(int64(end - fastSteady)); p.Irrecoverable != "campaign_latency_or_endpoint_failed" {
		t.Fatal(p)
	}
	result := CheckCampaignGate(bytes.NewReader([]byte(`{"a trailing write"`)), g, ControllerFastRehearsal, "", "")
	if result.Status != "incomplete" || result.Evidence.RejectedSequence != 0 {
		t.Fatal(result)
	}
	result = CheckCampaignGate(bytes.NewReader([]byte("{}\n")), g, ControllerFastRehearsal, "", "")
	if result.Status != "failed" || result.Evidence.RejectedSequence != 1 {
		t.Fatal(result)
	}
}

func TestOnHostLaneBindsLocalLatencyAndMutationCAS(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	apiKey := Credential{strings.Repeat("x", 32)}
	bridge := Credential{strings.Repeat("y", 32)}
	app := g.RunID + "-p0a0"
	tag := fmt.Sprintf(`"app:%s:1"`, fixtureUUID)
	var received atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+apiKey.value {
			t.Error("unexpected upstream auth")
			w.WriteHeader(401)
			return
		}
		if r.Method == http.MethodPost {
			if r.URL.Path != "/api/v1/apps/"+app+"/scale" || r.Header.Get("If-Match") != tag {
				t.Error("missing app scope or generation precondition")
				w.WriteHeader(400)
				return
			}
			w.Header().Set("ETag", fmt.Sprintf(`"app:%s:2"`, fixtureUUID))
			w.WriteHeader(202)
			fmt.Fprintf(w, `{"operation":"scale","resource":%q,"status":"accepted","generation":2}`, app)
			return
		}
		if r.URL.Path != "/api/v1/apps/"+app {
			t.Error("unexpected upstream path")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("ETag", tag)
		fmt.Fprintf(w, `{"id":%q,"project_id":%q,"name":%q,"image":%q,"desired_generation":1,"observed_generation":1,"observed_state":"running","desired_run_state":"running","replicas":1,"env_vars":{"SECRET":"leaked value"}}`, fixtureUUID, deploymentUUID, app, g.FixtureA)
	}))
	defer api.Close()
	var bound atomic.Bool
	var turnover atomic.Bool // another holder at every check
	var checks atomic.Int64
	h := newHostLaneServer(api.URL, g, key, testDigest("agent"), func(context.Context) string {
		if !bound.Load() {
			return ""
		}
		if turnover.Load() {
			return fmt.Sprint("container-", checks.Add(1))
		}
		return "container"
	})
	defer h.transport.CloseIdleConnections()
	a := &LabAgent{key: bridge, hostLanes: h}
	const tunnelDelay = 100 * time.Millisecond
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(tunnelDelay)
		a.ServeHTTP(w, r)
	}))
	defer tunnel.Close()
	c := newHTTPController(ControllerOptions{BaseURL: tunnel.URL, RequestTimeout: time.Second, Credential: apiKey})
	defer c.close()
	c.hostLanes = newHostLaneClient(tunnel.URL, g, bridge, h.collector)
	defer c.hostLanes.transport.CloseIdleConnections()
	job := &hostLaneJob{at: int64(time.Minute)}
	ctx := context.WithValue(context.Background(), hostLaneJobKey{}, job)
	if _, err := c.call(ctx, "POST", "/api/v1/apps/"+app+"/scale", []byte(`{"replicas":2}`), tag, true); err == nil || received.Load() != 0 {
		t.Fatal("credential sent to an unverified listener")
	}
	bound.Store(true)
	start := time.Now()
	r, err := c.call(ctx, "POST", "/api/v1/apps/"+app+"/scale", []byte(`{"replicas":2}`), tag, true)
	row := ControllerRow{Lane: MutationLane, Status: "mutation_accepted", HTTP: r.code, LatencyNS: r.latency, Identity: fixtureUUID, Generation: 2, HostTiming: job.receipt}
	e := CampaignEvent{Sample: &row, ScheduledNS: job.at}
	if err != nil || r.code != 202 || time.Since(start)-time.Duration(r.latency) < tunnelDelay || !verifyHostLaneSample(e, g, true, h.collector) {
		t.Fatal("on-host scale did not return a slot-bound local timing", err)
	}
	e.ScheduledNS += int64(time.Minute)
	if verifyHostLaneSample(e, g, true, h.collector) {
		t.Fatal("receipt replayed at another slot")
	}
	// The port may change hands while the agent lives.
	count := received.Load()
	bound.Store(false)
	if _, err = c.call(ctx, "POST", "/api/v1/apps/"+app+"/scale", []byte(`{"replicas":2}`), tag, true); err == nil || received.Load() != count {
		t.Fatal("credential sent after the listener changed")
	}
	bound.Store(true)
	turnover.Store(true) // between the dial and the request
	if _, err = c.call(ctx, "GET", "/api/v1/apps/"+app, nil, "", true); err == nil || received.Load() != count {
		t.Fatal("credential sent on a connection that another holder may have accepted")
	}
	turnover.Store(false)
	h.fence(context.Background())
	if _, err = c.call(ctx, "POST", "/api/v1/apps/"+app+"/scale", []byte(`{"replicas":2}`), tag, true); err == nil || received.Load() != count {
		t.Fatal("old controller changed a fixture after the takeover")
	}
	if _, err = c.call(ctx, "POST", "/api/v1/apps/foreign/scale", []byte(`{"replicas":2}`), tag, true); err == nil {
		t.Fatal("foreign target accepted")
	}
	r, err = c.call(ctx, "GET", "/api/v1/apps/"+app, nil, "", true)
	if err != nil || r.code != 200 || job.receipt.Operation != "read" {
		t.Fatal("read bypassed lane", err)
	}
	if strings.Contains(string(r.body), "env_vars") || strings.Contains(string(r.body), "leaked") {
		t.Fatal("agent forwarded a field that the controller does not check")
	}
}

func TestHostLaneBodyContainsOnlyCheckedFields(t *testing.T) {
	ready := `{"status":"not_ready","code":"docker_unavailable","components":{"database":"ready","docker":"unavailable","swarm":"not_checked","ingress":"not_checked"}}`
	for _, tc := range []struct {
		name, operation string
		code            int
		body, want      string
		refused         bool
	}{
		{name: "live", operation: "live", code: 200, body: `{"status":"live"}`, want: `{"status":"live"}`},
		{name: "live_extra", operation: "live", code: 200, body: `{"status":"live","path":"/var/lib"}`, refused: true},
		{name: "live_text", operation: "live", code: 200, body: `{"status":"open /var/lib: denied"}`, refused: true},
		{name: "not_ready", operation: "ready", code: 503, body: ready, want: ready},
		{name: "proxy", operation: "ready", code: 503, body: "dial unix /var/run/docker.sock", want: ""},
		{name: "internal_error", operation: "read", code: 500, body: `{"error":"open /var/lib/moduleos"}`, want: ""},
		{name: "refused_scale", operation: "scale", code: 412, body: `{"error":"raw"}`, want: ""},
		{name: "scale_text", operation: "scale", code: 202, body: `{"operation":"scale","resource":"other","status":"accepted","generation":2}`, refused: true},
		{name: "version_path", operation: "version", code: 200, body: `{"version":"/var/lib/moduleos","commit":"` + strings.Repeat("a", 40) + `","build_date":"2026-12-17T00:00:00Z"}`, refused: true},
		{name: "version", operation: "version", code: 200, body: `{"version":"0.1.0-rc.1","commit":"` + strings.Repeat("a", 40) + `","build_date":"2026-12-17T00:00:00Z"}`, want: `{"version":"0.1.0-rc.1","commit":"` + strings.Repeat("a", 40) + `","build_date":"2026-12-17T00:00:00Z"}`},
	} {
		got, err := laneBody(tc.operation, "app", tc.code, []byte(tc.body))
		if (err != nil) != tc.refused || string(got) != tc.want {
			t.Error(tc.name, string(got), err)
		}
	}
}

func TestPrefixCleanupRejectsDeletingStateRegressionAtScenarioBoundary(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	s := &semanticModel{g: g}
	name := g.RunID + "-h2"
	s.api(name, "read", 200, fixtureUUID, 1)
	s.api(name, "delete", 202, fixtureUUID, 1)
	s.api(name, "read", 200, fixtureUUID, 2).App.State = "reconciling"
	s.api(name, "read", 404, "", 0)
	var c scenarioCleanup
	c.observe(CampaignEvent{Type: "scenario_started"}, g.RunID)
	for _, e := range s.e {
		c.observe(e, g.RunID)
	}
	if c.firstViolation != 0 {
		t.Fatal("open scenario was treated as final")
	}
	c.observe(CampaignEvent{Type: "scenario_finished", Sequence: 6}, g.RunID)
	if c.firstViolation != 6 {
		t.Fatal("deletion facts did not stop subsequent scenarios")
	}
}
