package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type campaignVirtualClock struct {
	at    time.Time
	calls int
}

func (c *campaignVirtualClock) now() time.Time { c.calls++; return c.at }
func (c *campaignVirtualClock) wait(d time.Duration) (<-chan time.Time, func()) {
	c.at = c.at.Add(d)
	ch := make(chan time.Time, 1)
	ch <- c.at
	return ch, func() {}
}

type campaignTestBackend struct {
	ready                        CampaignReadiness
	prepared, cleaned, evaluated int
	scenarios                    []ScenarioID
	mode                         string
}

func (b *campaignTestBackend) preflight(context.Context) CampaignReadiness { return b.ready }
func (b *campaignTestBackend) prepare(_ context.Context, emit func(CampaignEvent) error) error {
	b.prepared++
	return emit(CampaignEvent{Type: "prepared"})
}
func (b *campaignTestBackend) sample(_ context.Context, j controllerJob) []ControllerRow {
	if j.lane == ResourceLane {
		if b.mode == "resource_identity" {
			return []ControllerRow{{Lane: ResourceLane, Status: "identity_mismatch", Diagnostic: "owner_mismatch"}}
		}
		return []ControllerRow{{Lane: ResourceLane, Status: "resource_sample", Resources: testCampaignResource()}}
	}
	if j.lane == ProbeLane {
		return []ControllerRow{{Lane: ProbeLane, Probe: LiveProbe, Status: "healthy", HTTP: 200}, {Lane: ProbeLane, Probe: ReadyProbe, Status: "healthy", HTTP: 200}, {Lane: ProbeLane, Probe: VersionProbe, Status: "healthy", HTTP: 200}}
	}
	status := "healthy"
	if j.lane == MutationLane {
		status = "mutation_accepted"
	}
	return []ControllerRow{{Lane: j.lane, Status: status, HTTP: 200}}
}
func (b *campaignTestBackend) scenario(ctx context.Context, a ScheduledAction, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.scenarios = append(b.scenarios, a.Scenario)
	if b.mode == "cancelled" {
		return nil, ctx.Err()
	}
	if b.mode == "scenario_identity" {
		return nil, liveFail("api_identity")
	}
	if a.Fault {
		for _, phase := range []Kind{Injection, Impairment, Restoration} {
			r := LabReceipt{Schema: LabVersion, RunID: "genesis-aaaaaaaaaaaaaaaa", Action: LabIdentity, Status: "observed", Reason: "ok", Observation: testLabObservation(LabGuard{Platform: LinuxARM64, Source: strings.Repeat("a", 40), SSEGlobal: 4, SSEPerApp: 2})}
			if emit(CampaignEvent{Type: "fault", Scenario: a.Scenario, Fault: &CampaignFault{Phase: phase, Lab: &r}}) != nil {
				return nil, errors.New("test_emit_failed")
			}
		}
	}
	r := []CampaignCaseReceipt{}
	for _, check := range a.Checks {
		r = append(r, CampaignCaseReceipt{a.Scenario, check, Pass, testDigest(string(check))})
	}
	if b.mode == "missing_receipt" {
		return nil, nil
	}
	if b.mode == "product_failure" {
		r[0].Verdict = Fail
	}
	return r, nil
}

func TestCampaignNumericGatesUseActualRowsAndResourceIntervals(t *testing.T) {
	for _, mode := range []string{"healthy", "planned_sse", "unplanned_sse", "malformed_sse", "silent_sse", "duplicate", "latency", "growth", "oom", "unknown_pid", "unknown_pid_during_fault", "missing_resources"} {
		t.Run(mode, func(t *testing.T) {
			m := newCampaignMetrics(ControllerFullRehearsal, false)
			m.observe(CampaignEvent{Type: "started"})
			for at := time.Duration(0); at < m.duration; at += 6 * time.Second {
				for _, id := range []string{fixtureUUID, deploymentUUID} {
					// One consumer stops without any error row.
					if mode == "silent_sse" && id == deploymentUUID && at > m.duration/2 {
						continue
					}
					// The SSE case closes both streams itself.
					if at > 30*time.Minute && at < 35*time.Minute {
						continue
					}
					r := ControllerRow{Lane: StreamLane, Status: "stream_frames", Identity: id, Count: 1, MaintenanceCapturedNS: int64(at)}
					m.observe(CampaignEvent{Type: "sample", ElapsedNS: int64(at), Sample: &r})
				}
			}
			m.streamCase = [2]int64{int64(30 * time.Minute), int64(35 * time.Minute)}
			if mode == "planned_sse" || mode == "unknown_pid_during_fault" || mode == "malformed_sse" {
				m.faults = []campaignImpairment{{scenario: Crash, from: int64(20 * time.Minute), to: int64(21 * time.Minute), recovered: int64(21 * time.Minute)}}
			}
			if mode == "planned_sse" || mode == "unplanned_sse" || mode == "malformed_sse" {
				status := "unavailable"
				if mode == "malformed_sse" {
					status = "invalid_response"
				}
				r := ControllerRow{Lane: StreamLane, Status: status}
				m.observe(CampaignEvent{Type: "sample", ElapsedNS: int64(20*time.Minute + time.Second), Sample: &r})
			}
			feed := func(lane ControllerLane, probe ProbeID, at time.Duration) {
				r := ControllerRow{Lane: lane, Probe: probe, Status: "healthy", LatencyNS: int64(20 * time.Millisecond)}
				if lane == MutationLane {
					r.Status = "mutation_accepted"
				}
				if mode == "latency" && lane == ReadLane {
					r.LatencyNS = int64(time.Second)
				}
				if lane == ResourceLane {
					r.Status = "resource_sample"
					r.Resources = testCampaignResource()
					r.Resources.CPUTimeNS = uint64(at)
					if mode == "growth" && at > m.duration/2 {
						r.Resources.RSSBytes = 512 << 20
					}
					if mode == "oom" && at > m.duration/2 {
						r.Resources.OOMKilled = true
					}
					if mode == "unknown_pid" && at > m.duration/2 {
						r.Resources.Process = testDigest("unplanned")
					}
					if mode == "unknown_pid_during_fault" && at == 20*time.Minute {
						r.Resources.Process = testDigest("unplanned-during-fault")
					}
					if mode == "missing_resources" {
						r.Status = "unavailable"
						r.Resources = nil
					}
				}
				e := CampaignEvent{Type: "sample", ScheduledNS: int64(at), ElapsedNS: int64(at) + r.LatencyNS, Sample: &r}
				r.MaintenanceCapturedNS = e.ElapsedNS
				m.observe(e)
				if mode == "duplicate" && at == 0 && lane == ReadLane {
					m.observe(e)
				}
			}
			for at := time.Duration(0); at < m.duration; at += m.interval(ReadLane, int64(at)) {
				feed(ReadLane, "", at)
			}
			for at := time.Duration(0); at < m.duration; at += 5 * time.Second {
				for _, p := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
					feed(ProbeLane, p, at)
				}
				feed(ResourceLane, "", at)
			}
			for at := time.Minute; at < m.duration; at += time.Minute {
				feed(MutationLane, "", at)
			}
			err := m.evaluate()
			good := mode == "healthy" || mode == "planned_sse"
			if good && err != nil {
				t.Fatal("good model rejected", err)
			}
			if !good && err == nil {
				t.Fatal("bad numeric evidence passed", mode)
			}
		})
	}
}

func TestNativeProcParserHandlesCommandParenthesesAndOverflow(t *testing.T) {
	fields := make([]string, 22)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "R"
	fields[11] = "100"
	fields[12] = "50"
	fields[21] = "10"
	cpu, rss, err := parseProcResources("42 (name with ) parentheses) "+strings.Join(fields, " "), 100, 4096)
	if err != nil || cpu != 1500000000 || rss != 40960 {
		t.Fatal("wrong proc metrics", cpu, rss, err)
	}
	fields[21] = "-1"
	if _, _, err := parseProcResources("42 (x) "+strings.Join(fields, " "), 100, 4096); err == nil {
		t.Fatal("negative rss accepted")
	}
	fields[21] = "10"
	fields[11] = "18446744073709551615"
	if _, _, err := parseProcResources("42 (x) "+strings.Join(fields, " "), 100, 4096); err == nil {
		t.Fatal("CPU overflow accepted")
	}
}

func testCampaignResource() *CampaignResources {
	return &CampaignResources{Process: testDigest("process"), Boot: testDigest("boot"), CPUTimeNS: 1, RSSBytes: 64 << 20, FDs: 32, DiskBytes: 1 << 30, FreeBytes: 512 << 20, DBBytes: 4096}
}
func (b *campaignTestBackend) streams(context.Context, func(CampaignEvent) error) func() bool {
	return func() bool { return true }
}
func (b *campaignTestBackend) cleanup(context.Context, func(CampaignEvent) error) error {
	b.cleaned++
	if b.mode == "cleanup_failure" || b.mode == "both_failure" {
		return errors.New("closed_cleanup_failure")
	}
	return nil
}
func (b *campaignTestBackend) evaluate(context.Context) error { b.evaluated++; return nil }
func (b *campaignTestBackend) close()                         {}

func TestFullCampaignEngineExecutesSameCompleteOrderWithVirtualTime(t *testing.T) {
	for _, mode := range []ControllerMode{ControllerCampaign, ControllerFullRehearsal} {
		t.Run(string(mode), func(t *testing.T) {
			clock := &campaignVirtualClock{at: time.Now()}
			b := &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}
			o := ControllerOptions{Mode: mode, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
			r := runCampaignWorkers(context.Background(), o, b, io.Discard, clock, func(f func()) { f() })
			want := "campaign_evidence_collected"
			if mode == ControllerFullRehearsal {
				want = "full_rehearsal_completed"
			}
			if r.End != want || r.Qualification != NotQualified || r.Cleanup != Pass || len(r.CompletedScenarios) != 17 || b.prepared != 1 || b.cleaned != 1 || b.evaluated != 1 {
				t.Fatalf("end-to-end model failed: %+v", r)
			}
			for i, s := range CampaignSchedule() {
				if b.scenarios[i] != s.Scenario {
					t.Fatal("schedule reordered")
				}
			}
			if mode == ControllerCampaign && r.ElapsedNS < int64(24*time.Hour) {
				t.Fatal("shortened full campaign")
			}
			if mode == ControllerFullRehearsal && (r.ElapsedNS >= int64(24*time.Hour) || r.ElapsedNS <= int64(time.Hour)) {
				t.Fatal("not an honest compressed schedule")
			}
		})
	}
}
func TestCampaignPreflightStopsBeforeEffectsEvidenceAndClock(t *testing.T) {
	for _, kind := range []string{"hook", "gate", "input", "not_ready"} {
		t.Run(kind, func(t *testing.T) {
			b := &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}
			switch kind {
			case "hook":
				b.ready.MissingHooks = []ScenarioID{SocketLoss}
			case "gate":
				b.ready.MissingGates = []GateID{"independent_fault_reversal_watchdog"}
			case "input":
				b.ready.MissingInputs = []string{"signed_candidate_bundle"}
			case "not_ready":
				b.ready.End = "invalid"
			}
			clock := &campaignVirtualClock{at: time.Now()}
			var out strings.Builder
			r := runCampaign(context.Background(), ControllerOptions{Mode: ControllerCampaign}, b, &out, clock)
			if r.End != "preflight_refused" || b.prepared != 0 || b.cleaned != 0 || clock.calls != 0 || out.Len() != 0 {
				t.Fatal("preflight side effect")
			}
		})
	}
}
func TestCampaignRejectsMissingReceiptsAndProductFailure(t *testing.T) {
	for _, mode := range []string{"missing_receipt", "product_failure", "cleanup_failure"} {
		t.Run(mode, func(t *testing.T) {
			clock := &campaignVirtualClock{at: time.Now()}
			b := &campaignTestBackend{mode: mode, ready: CampaignReadiness{End: "ready"}}
			o := ControllerOptions{Mode: ControllerFullRehearsal, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
			r := runCampaignWorkers(context.Background(), o, b, io.Discard, clock, func(f func()) { f() })
			if r.End == "full_rehearsal_completed" || r.Qualification != NotQualified || b.cleaned != 1 {
				t.Fatal("failure hidden", r.End)
			}
			if mode == "product_failure" && !r.RecordedFailure {
				t.Fatal("product assertion downgraded")
			}
			if mode == "cleanup_failure" && r.Cleanup != Fail {
				t.Fatal("cleanup hidden")
			}
		})
	}
}

func TestCampaignRecordsFirstAssertionReason(t *testing.T) {
	for _, tc := range []struct {
		mode, reason string
		lane         ControllerLane
	}{
		{"scenario_identity", "api_identity", ScenarioLane},
		{"resource_identity", "owner_mismatch", ResourceLane},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			clock := &campaignVirtualClock{at: time.Now()}
			b := &campaignTestBackend{mode: tc.mode, ready: CampaignReadiness{End: "ready"}}
			o := ControllerOptions{Mode: ControllerFullRehearsal, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
			var output bytes.Buffer
			r := runCampaignWorkers(context.Background(), o, b, &output, clock, func(f func()) { f() })
			if r.End != "assertion_failed" || !r.RecordedFailure || r.FailedScenario != BindData ||
				r.FailureStage != string(tc.lane) || r.FailureReason != tc.reason {
				t.Errorf("assertion reason missing from result: %+v", r)
			}
			found := false
			for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
				var e CampaignEvent
				if err := json.Unmarshal(line, &e); err != nil {
					t.Fatal(err)
				}
				if e.Type == "failed" && e.Lane == tc.lane && e.Reason == tc.reason {
					found = true
					if e.Scenario != BindData {
						t.Errorf("expected active scenario, got %s", e.Scenario)
					}
				}
				if e.Type == "cleanup_started" {
					break
				}
			}
			if !found {
				t.Error("assertion reason missing from evidence before cleanup")
			}
		})
	}
}

func TestCampaignFailureReasonsAreScopedAndAllowlisted(t *testing.T) {
	const run = "genesis-aaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		event CampaignEvent
		valid bool
	}{
		{CampaignEvent{Type: "failed", Scenario: Restore, Lane: ResourceLane, Reason: "owner_mismatch"}, true},
		{CampaignEvent{Type: "failed", Scenario: Restore, Lane: ReadLane, Reason: "owner_mismatch"}, false},
		{CampaignEvent{Type: "failed", Scenario: Restore, Lane: ScenarioLane, Reason: "raw internal error"}, false},
		{CampaignEvent{Type: "failed", Scenario: Restore, Lane: ScenarioLane, Reason: "preflight_transport"}, false},
		{CampaignEvent{Type: "failed", Scenario: LostResponse, Reason: "preflight_transport"}, true},
		{CampaignEvent{Type: "scenario_finished", Scenario: LostResponse, Reason: "preflight_transport"}, false},
	} {
		if validCampaignEvent(tc.event, run) != tc.valid {
			t.Errorf("unexpected validation for %+v", tc.event)
		}
	}
}

func TestCampaignCleanupAvoidsWritesDuringRestoreRollback(t *testing.T) {
	o := controllerTestOptions()
	h := newHTTPController(o)
	defer h.close()
	calls := 0
	h.client.Transport = proofRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected request during rollback")
	})
	marker := replayApp{Name: "genesis-aaaaaaaaaaaaaaaa-marker", ID: fixtureUUID}
	b := &campaignRuntime{
		http: h, restorePending: true,
		live: &liveCases{http: h, owned: map[string]replayApp{marker.Name: marker}},
	}
	err := b.cleanup(context.Background(), func(CampaignEvent) error { return nil })
	var f *liveFailure
	if !errors.As(err, &f) || f.reason != "restore_uncommitted" || calls != 0 {
		t.Fatalf("cleanup did not stop before contacting an unverified writer: %v (%d calls)", err, calls)
	}
}
func TestFullRehearsalKeepsBudgetsAndNonOverlappingAbsoluteWindows(t *testing.T) {
	slots, duration := fullCampaignSlots(ControllerFullRehearsal, false)
	for i, s := range slots {
		source := CampaignSchedule()[i]
		if s.originalNS != source.AtNS || s.action.BudgetNS != source.BudgetNS || s.action.Scenario != source.Scenario {
			t.Fatal("weakened budget or lost original time")
		}
		if i > 0 && s.action.AtNS < slots[i-1].action.AtNS+slots[i-1].action.BudgetNS {
			t.Fatal("overlapping rehearsal windows")
		}
	}
	if duration >= 24*time.Hour {
		t.Fatal("not accelerated")
	}
}
func TestCampaignEvidenceRejectsUnknownPayloadAndBrokenWriter(t *testing.T) {
	s := &campaignSink{w: alwaysBrokenWriter{}, run: "genesis-aaaaaaaaaaaaaaaa", clock: &campaignVirtualClock{at: time.Now()}}
	if s.emit(CampaignEvent{Type: "started"}) == nil || !s.failed {
		t.Fatal("collector error lost")
	}
	e := CampaignEvent{Type: "live", Live: &LiveEvent{RunID: s.run, Kind: "intent", Stage: "fixture_intent", Application: "foreign-private-name"}}
	if validCampaignEvent(e, s.run) {
		t.Fatal("foreign intent serialized")
	}
	if _, err := json.Marshal(CampaignInputs{LabKey: Credential{strings.Repeat("k", 64)}}); err != nil {
		t.Fatal(err)
	}
}

func TestIntegratedRuntimeOneLeaseFourProjectsTwelveAppsH2SSEAndCleanup(t *testing.T) {
	for _, mode := range []string{"", "delayed_release"} {
		t.Run("mode_"+mode, func(t *testing.T) { checkIntegratedRuntimeOracle(t, mode) })
	}
}

func checkIntegratedRuntimeOracle(t *testing.T, mode string) {
	t.Helper()
	o, m := liveModelOptions(t, mode)
	opts := ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}}
	b := newCampaignRuntime(opts)
	defer b.close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	count := 0
	cleanupProof := cleanupFacts{}
	required := projectProofRequired
	projectProofRequired = time.Time{}
	defer func() { projectProofRequired = required }()
	emit := func(e CampaignEvent) error {
		count++
		if !validCampaignEvent(e, o.Guard.RunID) {
			t.Fatal("invalid integrated event", e.Type)
		}
		if e.API != nil {
			cleanupProof.api(e.API)
		}
		cleanupProof.lab(e.Lab, o.Guard.RunID)
		if e.Live != nil {
			cleanupProof.live(e.Live, o.Guard.RunID)
			cleanupProof.lab(e.Live.Lab, o.Guard.RunID)
		}
		if e.State != nil {
			cleanupProof.lab(e.State.Runtime, o.Guard.RunID)
		}
		return nil
	}
	// Invoke concrete components, not public preflight bypasses. No live target:
	// both channels terminate at the protocol fixture created by this test.
	if err := b.prepare(ctx, emit); err != nil {
		t.Fatal("full workload preparation", err)
	}
	if len(b.http.apps) != 12 || len(m.projects) != 4 || len(m.apps) != 12 {
		t.Fatal("not the full workload")
	}
	// Upgrade the protocol-only fixture to signed sanitized observations for
	// independent oracle tests. This is a test transport, never a public bypass.
	proofGuard, signer, _ := nativeTestGuard(t)
	proofGuard.AppRoot = o.Guard.AppRoot
	proofGuard.StateDir = o.Guard.StateDir
	proofGuard.Faults.RotationKeyFile = filepath.Join(proofGuard.StateDir, "next-key")
	proofGuard.Faults.AgentSigningKeyFile = filepath.Join(proofGuard.StateDir, "signer")
	b.o.Campaign.Guard = proofGuard
	b.live.o.Guard = proofGuard
	b.candidate = &VerifiedCandidate{Agent: testDigest("model-agent"), Witness: testDigest("model-witness")}
	baseTransport := b.lab.client.Transport
	b.lab.client.Transport = proofRoundTrip(func(r *http.Request) (*http.Response, error) {
		response, e := baseTransport.RoundTrip(r)
		if e != nil {
			return response, e
		}
		data, e := io.ReadAll(response.Body)
		response.Body.Close()
		if e != nil {
			return nil, e
		}
		var envelope labEnvelope
		if json.Unmarshal(data, &envelope) != nil {
			return nil, fmt.Errorf("model_envelope")
		}
		envelope.Receipt.Collector = b.candidate.Agent
		envelope.Receipt.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(signer, canonicalLabReceipt(envelope.Receipt)))
		payload, _ := json.Marshal(encodeLabEnvelope(o.LabKey.value, envelope.Receipt))
		response.Body = io.NopCloser(bytes.NewReader(payload))
		response.ContentLength = int64(len(payload))
		return response, nil
	})
	for _, id := range []ScenarioID{BindData, Concurrency, SSE, ObserverPath, Crash, Shutdown, BaselineEarly, BaselineLate} {
		var action ScheduledAction
		for _, s := range CampaignSchedule() {
			if s.Scenario == id {
				action = s
			}
		}
		r, err := b.scenario(ctx, action, emit)
		if err != nil || !campaignReceipts(action, r) {
			t.Fatal("integrated hook", id, err)
		}
	}
	// A full disk: the record is lost, the run's own resources still go.
	lost := false
	if err := b.cleanup(ctx, func(e CampaignEvent) error {
		if err := emit(e); err != nil {
			return err
		}
		lost = true
		return errors.New("campaign_evidence_failed")
	}); err != nil || !lost {
		t.Fatal("scoped cleanup", err)
	}
	if !cleanupProof.complete() {
		t.Fatal("real cleanup producer omitted offline-verifiable absence records")
	}
	if len(m.apps) != 0 || len(m.projects) != 0 || m.streamTotal != 0 || count < 30 {
		t.Fatal("cleanup/collection incomplete")
	}
}

func TestMetricsRequireEveryAcceptedScaleToBeObserved(t *testing.T) {
	for _, mode := range []string{"read", "cleanup", "never", "older_generation", "unhealthy_read", "pending_cleanup", "late_read", "late_cleanup", "replaced", "read_recorded_first"} {
		t.Run(mode, func(t *testing.T) {
			m := newCampaignMetrics(ControllerOneHour, true)
			m.observe(CampaignEvent{Type: "started"})
			at := int64(time.Minute)
			observe := func(r ControllerRow) { m.observe(CampaignEvent{Type: "sample", ElapsedNS: at, Sample: &r}) }
			read := ControllerRow{Lane: ReadLane, Status: "healthy", Identity: fixtureUUID, Generation: 4, ObservedGeneration: 4}
			if mode == "read_recorded_first" {
				observe(read)
			}
			observe(ControllerRow{Lane: MutationLane, Status: "mutation_accepted", Identity: fixtureUUID, Generation: 4})
			cleanup := &APIProof{Action: "read", HTTP: 200, App: &AppProof{ID: fixtureUUID, Generation: 4, Observed: 4, State: "running"}}
			at += int64(scaleDeadline)
			if strings.HasPrefix(mode, "late_") {
				at++
			}
			switch mode {
			case "read", "late_read":
				observe(read)
			case "replaced":
				observe(ControllerRow{Lane: MutationLane, Status: "mutation_accepted", Identity: fixtureUUID, Generation: 5})
				read.Generation, read.ObservedGeneration = 5, 5
				observe(read)
			case "older_generation":
				read.ObservedGeneration = 3
				observe(read)
			case "unhealthy_read":
				read.Status = "unavailable"
				observe(read)
			case "cleanup", "late_cleanup":
				m.observe(CampaignEvent{Type: "api", ElapsedNS: at, API: cleanup})
			case "pending_cleanup":
				cleanup.App.Observed = 3
				m.observe(CampaignEvent{Type: "api", ElapsedNS: at, API: cleanup})
			}
			if err := m.scalesObserved(); (err == nil) != (mode == "read" || mode == "cleanup" || mode == "read_recorded_first") {
				t.Fatal(err)
			}
		})
	}
}

func TestFaultExclusionStartsWhenNothingWasDispatchedBefore(t *testing.T) {
	m := newCampaignMetrics(ControllerOneHour, true)
	at := func(s float64) int64 { return int64(s * float64(time.Second)) }
	m.observe(CampaignEvent{Type: "started"})
	m.observe(CampaignEvent{Type: "fault_intent", Scenario: EngineRestart, ElapsedNS: at(10)})
	m.observe(CampaignEvent{Type: "state", Scenario: EngineRestart, ElapsedNS: at(20), State: &StateReceipt{Stage: "before"}})
	for i, phase := range []Kind{Injection, Impairment, Restoration} {
		m.observe(CampaignEvent{Type: "fault", Scenario: EngineRestart, ElapsedNS: at(21 + float64(i)), Fault: &CampaignFault{Phase: phase}})
	}
	for _, tc := range []struct {
		name                   string
		slot, captured, record float64
		want                   bool
	}{
		{"during_the_preparation", 15, 15.5, 15.5, false},
		{"recorded_after_the_dispatch", 15, 19, 22, false},
		{"during_the_fault", 20, 20.5, 20.5, true},
	} {
		s := campaignMetricSample{lane: ProbeLane, probe: LiveProbe, status: "unavailable", at: at(tc.slot), captured: at(tc.captured), elapsed: at(tc.record)}
		if m.invalid || m.excluded(s) != tc.want {
			t.Fatal(tc.name, m.invalid)
		}
	}
}

type proofRoundTrip func(*http.Request) (*http.Response, error)

func (f proofRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIntegratedBaselineRetainsPendingMutationDeadline(t *testing.T) {
	for _, name := range []string{"baseline", "baseline_expired", "final", "final_expired"} {
		t.Run(name, func(t *testing.T) {
			expired := strings.HasSuffix(name, "_expired")
			o, m := liveModelOptions(t, "")
			opts := ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}}
			b := newCampaignRuntime(opts)
			defer b.close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := b.prepare(ctx, func(CampaignEvent) error { return nil }); err != nil {
				t.Fatal(err)
			}
			owned := b.http.apps[0]
			owned.changed = time.Now()
			if expired {
				owned.changed = time.Now().Add(-121 * time.Second)
			}
			m.mu.Lock()
			a := m.apps[owned.app.Name]
			a.ObservedGeneration = 0
			m.apps[a.Name] = a
			m.mu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				timer := time.NewTimer(50 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
				case <-timer.C:
					m.mu.Lock()
					a.ObservedGeneration = a.DesiredGeneration
					m.apps[a.Name] = a
					m.mu.Unlock()
				}
			}()
			var err error
			if strings.HasPrefix(name, "final") {
				err = b.scalesConverged(ctx)
			} else {
				_, err = b.baselineFor(ctx, BaselineEarly, func(CampaignEvent) error { return nil })
			}
			if (err != nil) != expired || (expired && owned.changed.IsZero()) {
				t.Fatal("baseline reset deadline or rejected valid pending convergence", expired, err)
			}
			<-done
		})
	}
}

func TestIntegratedShutdownRejectsUnknownOrNonzeroExit(t *testing.T) {
	for _, mode := range []string{"unknown_exit", "nonzero_exit"} {
		t.Run(mode, func(t *testing.T) {
			o, _ := liveModelOptions(t, mode)
			opts := ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}}
			b := newCampaignRuntime(opts)
			defer b.close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := b.prepare(ctx, func(CampaignEvent) error { return nil }); err != nil {
				t.Fatal(err)
			}
			faults := 0
			_, err := b.stopAndRecover(ctx, Shutdown, LabControlTerm, func(e CampaignEvent) error {
				if e.Type == "fault" {
					faults++
				}
				return nil
			})
			if err == nil || faults != 0 {
				t.Fatal("unknown/nonzero shutdown exit manufactured graceful proof", mode)
			}
		})
	}
}

type campaignCancellationBackend struct {
	campaignTestBackend
	active atomic.Int64
	unsafe atomic.Bool
}

func TestIntegratedPartialSetupCannotReportSuccessfulCleanup(t *testing.T) {
	for _, mode := range []string{"project_lost_ack", "project_malformed_ack", "marker_not_converged", "foreign_create_partial"} {
		t.Run(mode, func(t *testing.T) {
			o, m := liveModelOptions(t, mode)
			opts := ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}}
			b := newCampaignRuntime(opts)
			defer b.close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := b.prepare(ctx, func(CampaignEvent) error { return nil })
			if strings.HasPrefix(mode, "project_") {
				if err == nil || !b.live.uncertain {
					t.Fatal("unknown project acceptance not retained")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				b.live.output = campaignLiveWriter{func(CampaignEvent) error { return nil }, o.Guard.RunID, nil}
				if mode == "marker_not_converged" {
					short, stop := context.WithTimeout(ctx, 150*time.Millisecond)
					err = b.live.runtimeCase(short)
					stop()
					if err == nil || !b.live.markerPrepared || b.live.marker.ID == "" {
						t.Fatal("bind preparation lost on convergence failure")
					}
				} else {
					err = b.live.foreignCase(ctx)
					if err == nil || !b.live.foreignPrepared || !b.live.uncertain {
						t.Fatal("partial unmanaged create lost cleanup responsibility")
					}
				}
			}
			cleanupErr := b.cleanup(ctx, func(CampaignEvent) error { return nil })
			if mode == "marker_not_converged" {
				if cleanupErr != nil || m.markerPrepared || b.live.markerPrepared {
					t.Fatal("acknowledged marker fixture was not removed through ledger", cleanupErr)
				}
			} else if cleanupErr == nil {
				t.Fatal("unknown acceptance produced successful cleanup")
			}
		})
	}
}

func (b *campaignCancellationBackend) sample(ctx context.Context, j controllerJob) []ControllerRow {
	b.active.Add(1)
	defer b.active.Add(-1)
	<-ctx.Done()
	return b.campaignTestBackend.sample(ctx, j)
}
func (b *campaignCancellationBackend) scenario(ctx context.Context, _ ScheduledAction, _ func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.active.Add(1)
	defer b.active.Add(-1)
	<-ctx.Done()
	return nil, liveInvalid("timeout")
}
func (b *campaignCancellationBackend) cleanup(ctx context.Context, emit func(CampaignEvent) error) error {
	if b.active.Load() != 0 || ctx.Err() != nil {
		b.unsafe.Store(true)
	}
	return b.campaignTestBackend.cleanup(ctx, emit)
}
func TestCampaignCancellationDrainsWritersBeforeIndependentCleanup(t *testing.T) {
	b := &campaignCancellationBackend{campaignTestBackend: campaignTestBackend{ready: CampaignReadiness{End: "ready"}}}
	o := ControllerOptions{Mode: ControllerFullRehearsal, Campaign: &CampaignInputs{Guard: LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	r := runCampaign(ctx, o, b, io.Discard, realCampaignClock{})
	if r.End != "cancelled" || r.Qualification != NotQualified || b.active.Load() != 0 || b.unsafe.Load() || b.cleaned != 1 || r.Cleanup != Pass {
		t.Fatal("cancelled campaign overlapped cleanup or became successful", r)
	}
}
