package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func transitionMetrics(t *testing.T) (*campaignMetrics, LabObservation) {
	t.Helper()
	g, _, _ := nativeTestGuard(t)
	o := testLabObservation(g)
	m := newCampaignMetrics(ControllerFullRehearsal, false)
	m.observe(CampaignEvent{Type: "started"})
	m.baseBoot = o.Boot
	m.planned[o.ControlProcess] = o.Boot
	return m, o
}

func TestMalformedLabHTTPResponseIsHardProtocolFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("NOT_HTTP\r\n\r\n")
		rw.Flush()
	}))
	defer server.Close()
	c, err := NewLabClient(server.URL, "genesis-aaaaaaaaaaaaaaaa", Credential{strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.readContinuity = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r, err := c.Do(ctx, LabRequest{Action: LabResources})
	if err == nil || err.Error() != "lab_response_invalid" || resourceTemporarilyUnavailable(r, err) {
		t.Fatal("malformed HTTP protocol became exempt absence", err)
	}
}

type slotContextBackend struct {
	*campaignTestBackend
	t             *testing.T
	start         time.Time
	seen, clipped bool
	timeout       time.Duration
}

func (b *slotContextBackend) sample(ctx context.Context, j controllerJob) []ControllerRow {
	if j.lane == MutationLane {
		value, ok := ctx.Value(mutationSlotKey{}).(time.Time)
		if !ok || !value.Equal(b.start.Add(j.at)) {
			b.t.Error("worker launcher lost or changed original mutation slot")
		}
		b.seen = true
		if deadline, ok := ctx.Deadline(); ok && deadline.Before(value.Add(b.timeout)) {
			b.clipped = true
		}
	}
	return b.campaignTestBackend.sample(ctx, j)
}
func TestWorkerLauncherPreservesSlotThroughClippedDeadline(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	start := time.Now()
	clock := &campaignVirtualClock{at: start}
	b := &slotContextBackend{campaignTestBackend: &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}, t: t, start: start, timeout: time.Second}
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(time.Hour))
	defer cancel()
	r := runCampaignWorkers(ctx, ControllerOptions{Mode: ControllerFullRehearsal, RequestTimeout: time.Second, Campaign: &CampaignInputs{Guard: g}}, b, &bytes.Buffer{}, clock, func(f func()) { f() })
	if r.End != "full_rehearsal_completed" || !b.seen || !b.clipped {
		t.Fatal("launcher regression fixture did not cover clipped mutations", r.End, b.seen, b.clipped)
	}
}

func TestNativeObservationRequiresCurrentBootButFinalizeCanBeObservationOnly(t *testing.T) {
	for _, finalize := range []bool{false, true} {
		m, o := transitionMetrics(t)
		r := &NativeReceipt{Operation: NativeObserve, Scenario: SocketLoss, Observation: &o}
		if finalize {
			r.Operation = NativeFinalize
			r.Scenario = ""
		}
		m.checkNativeBoot(r, r.Scenario)
		if m.invalid == finalize {
			t.Fatal("native boot agreement policy wrong", finalize)
		}
	}
}

func TestDelayedNewBootAfterPromotionStillRechecksOverlap(t *testing.T) {
	m, o := transitionMetrics(t)
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m.reboot = &metricReboot{promoted: true, firstNewUTC: at.Add(2 * time.Minute), lastOldUTC: at.Add(time.Minute)}
	m.checkBootAt(o.Boot, "", at.Format(time.RFC3339Nano))
	if !m.invalid {
		t.Fatal("post-promotion delivery bypassed old/new overlap")
	}
}

func TestCanaryGapsNeverBorrowAnyFaultExemption(t *testing.T) {
	for _, id := range []ScenarioID{SocketLoss, EngineRestart, IngressLoss, Reboot, Crash, Shutdown, Restore, Rotation} {
		m, _ := transitionMetrics(t)
		m.faults = []campaignImpairment{{scenario: id, from: 1, to: int64(time.Minute), recovered: int64(time.Minute)}}
		for _, probe := range []ProbeID{directCanary, ingressCanary} {
			if m.unexplainedGap(campaignMetricSample{lane: ProbeLane, probe: probe}, 0, int64(time.Minute)) != int64(time.Minute) {
				t.Fatal("fault hid true canary observation gap", id, probe)
			}
		}
	}
}

func TestResourceProtocolAndSignedCounterErrorsCannotBecomeAbsence(t *testing.T) {
	protocol := &url.Error{Op: "Get", URL: "http://127.0.0.1/", Err: &http.ProtocolError{ErrorString: "malformed response"}}
	if temporaryHTTPFailure(protocol) {
		t.Fatal("HTTP protocol error treated as transport loss")
	}
	r := LabReceipt{Schema: LabVersion, Reason: "deadline", Observation: LabObservation{Resources: testCampaignResource()}}
	r.Observation.Resources.OOMKilled = true
	if resourceTemporarilyUnavailable(r, errors.New("lab_observation_invalid")) {
		t.Fatal("signed OOM discarded under deadline")
	}
	if requestFailure(context.Background(), errors.New("api_body")) != InvalidResponse {
		t.Fatal("API protocol corruption treated as outage")
	}
}

func TestPauseEmissionMissesDeadlineAsGapNotBackfilledSample(t *testing.T) {
	start := time.Now()
	clock := &campaignVirtualClock{at: start.Add(62 * time.Second)}
	var data bytes.Buffer
	s := campaignSink{w: &data, run: "genesis-aaaaaaaaaaaaaaaa", clock: clock, start: start, requestTimeout: time.Second}
	ref := MaintenanceRef{SocketLoss, testDigest("lease"), intentFreeze}
	row := ControllerRow{Lane: MutationLane, Status: "maintenance_paused", Maintenance: &ref, MaintenanceCapturedNS: int64(60*time.Second + time.Millisecond)}
	if err := s.emit(CampaignEvent{Type: "sample", ScheduledNS: int64(time.Minute), Sample: &row}); err != nil {
		t.Fatal(err)
	}
	var event CampaignEvent
	if err := json.Unmarshal(bytes.TrimSpace(data.Bytes()), &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "schedule_gap" || event.Lane != MutationLane || event.Sample != nil {
		t.Fatal("late pause emitted as observed slot")
	}
}

func TestExplicitMissedSlotCannotInflateSampleCoverage(t *testing.T) {
	var data bytes.Buffer
	s := campaignSink{w: &data, run: "genesis-aaaaaaaaaaaaaaaa", clock: &campaignVirtualClock{at: time.Now()}}
	row := ControllerRow{Lane: MutationLane, Status: "schedule_gap"}
	if err := s.emit(CampaignEvent{Type: "sample", ScheduledNS: int64(time.Minute), Sample: &row}); err != nil {
		t.Fatal(err)
	}
	var event CampaignEvent
	json.Unmarshal(bytes.TrimSpace(data.Bytes()), &event)
	if event.Type != "schedule_gap" || event.Sample != nil {
		t.Fatal("unobserved slot counted as sample")
	}
}

func TestPreHTTPRequestTimeoutStillCapturesObservation(t *testing.T) {
	h := newHTTPController(controllerTestOptions())
	defer h.close()
	a := &controllerApp{}
	h.apps = []*controllerApp{a, {}}
	a.mu.Lock()
	defer a.mu.Unlock()
	b := &campaignRuntime{http: h, campaignStart: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	rows := b.sample(ctx, controllerJob{lane: ReadLane, slot: 1})
	if len(rows) != 1 || rows[0].Status != "timeout" || rows[0].MaintenanceCapturedNS <= 0 {
		t.Fatal("pre-HTTP timeout missing capture", rows)
	}
}

func TestBareNewBootDefersTimestampJudgmentButNotConflictingID(t *testing.T) {
	m, old := transitionMetrics(t)
	m.reboot = &metricReboot{injected: true, boots: map[string]bool{}}
	newBoot := testDigest("new")
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m.checkBootAt(newBoot, Reboot, "")
	m.checkBootAt(old.Boot, "", at.Format(time.RFC3339Nano))
	if m.invalid {
		t.Fatal("older signed observation rejected before a timestamped cutoff existed")
	}
	m.checkBootAt(newBoot, Reboot, at.Add(time.Second).Format(time.RFC3339Nano))
	if m.invalid {
		t.Fatal("disjoint UTC epochs rejected")
	}
	m.checkBootAt(testDigest("third"), Reboot, at.Add(2*time.Second).Format(time.RFC3339Nano))
	if !m.invalid {
		t.Fatal("extra boot ID accepted")
	}
}

func TestLabMediaAndEncodingFailuresAreProtocolNotAvailability(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	key := Credential{strings.Repeat("b", 64)}
	for _, tc := range []struct {
		media, encoding string
		valid           bool
	}{{"application/json; charset=utf-8", "", true}, {"application/json; invalid", "", false}, {"application/json", "gzip", false}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req LabRequest
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &req)
			receipt := LabReceipt{Schema: LabVersion, RunID: g.RunID, Sequence: req.Sequence, Action: req.Action, Request: hashLab(raw), Status: "observed", Reason: "ok", Observation: testLabObservation(g)}
			w.Header().Set("Content-Type", tc.media)
			w.Header().Set("Content-Encoding", tc.encoding)
			json.NewEncoder(w).Encode(encodeLabEnvelope(key.value, receipt))
		}))
		c, err := NewLabClient(server.URL, g.RunID, key)
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.Do(context.Background(), LabRequest{Action: LabResources})
		c.Close()
		server.Close()
		if (err == nil) != tc.valid || (!tc.valid && resourceTemporarilyUnavailable(r, err)) {
			t.Fatal("resource header policy", tc.media, tc.encoding, err)
		}
	}
}

func TestNativeBootIDsWithoutRuntimeObservationCannotHideSecondReboot(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		m, old := transitionMetrics(t)
		r := NativeReceipt{Scenario: Reboot, Operation: NativePrepare, OriginalBoot: old.Boot, CurrentBoot: old.Boot, Lease: testDigest("lease"), Nonce: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		metricNative(m, 1, r)
		r.Operation, r.Injected, r.CurrentBoot = NativeInject, true, testDigest("boot-b")
		metricNative(m, 2, r)
		if m.invalid {
			t.Fatal("first signed bare boot rejected")
		}
		r.Operation, r.Nonce = NativeObserve, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		o := old
		o.Boot = testDigest("boot-c")
		r.Observation = &o
		if !mismatch {
			r.CurrentBoot = o.Boot
		}
		metricNative(m, 3, r)
		if !m.invalid {
			t.Fatal("bare boot epoch/mismatched signed observation escaped")
		}
	}
}

func TestGapCountsUnexplainedTimeBeforeAndAfterTurnover(t *testing.T) {
	m, _ := transitionMetrics(t)
	ref := MaintenanceRef{SocketLoss, testDigest("lease"), relaySetup}
	m.maintenance[ref] = &maintenanceWindow{ref: ref, from: int64(50 * time.Second), to: int64(100 * time.Second), closed: true, command: true, observed: true}
	s := campaignMetricSample{lane: ReadLane, maintenance: &ref, captured: int64(60 * time.Second)}
	if m.unexplainedGap(s, int64(time.Second), int64(60*time.Second)) <= int64(30*time.Second) {
		t.Fatal("pre-turnover blackout hidden")
	}
	if m.unexplainedGap(s, int64(40*time.Second), int64(140*time.Second)) <= int64(30*time.Second) {
		t.Fatal("post-turnover blackout hidden")
	}
	if m.unexplainedGap(s, int64(40*time.Second), int64(110*time.Second)) > int64(30*time.Second) {
		t.Fatal("proved turnover counted as unexplained")
	}
	s.lane, s.probe = ProbeLane, directCanary
	if m.unexplainedGap(s, int64(40*time.Second), int64(110*time.Second)) <= int64(30*time.Second) {
		t.Fatal("canary gap exempted")
	}
}

func TestResourceErrorsSeparateTemporaryAbsenceFromIdentityAndProtocolFailure(t *testing.T) {
	for _, tc := range []struct {
		reason, err string
		temporary   bool
	}{
		{"", "lab_transport", true}, {"not_converged", "lab_observation_invalid", true},
		{"candidate_mismatch", "lab_observation_invalid", false}, {"owner_mismatch", "lab_observation_invalid", false},
		{"", "lab_signature_invalid", false}, {"", "lab_response_invalid", false}, {"", "lab_client_uncertain", false},
	} {
		r := LabReceipt{}
		if tc.reason != "" {
			r.Schema = LabVersion
			r.Reason = tc.reason
		}
		if resourceTemporarilyUnavailable(r, errors.New(tc.err)) != tc.temporary {
			t.Fatal("resource error reclassified", tc.reason, tc.err)
		}
	}
}

func TestPausedSlotMustMatchManifestRequestTimeout(t *testing.T) {
	m, _ := transitionMetrics(t)
	m.requestTimeout = time.Second
	ref := MaintenanceRef{SocketLoss, testDigest("lease"), intentFreeze}
	m.maintenance[ref] = &maintenanceWindow{ref: ref, from: 1, to: int64(90 * time.Second), closed: true, command: true}
	s := campaignMetricSample{lane: MutationLane, at: int64(time.Minute), captured: int64(80 * time.Second), elapsed: int64(80 * time.Second), status: "maintenance_paused", maintenance: &ref}
	if m.maintenanceExcluded(s) {
		t.Fatal("20-second late pause passed a one-second slot")
	}
}

func TestClippedParentDeadlineDoesNotMoveFrozenSlot(t *testing.T) {
	now := time.Now()
	slot := now.Add(-250 * time.Millisecond)
	b := &campaignRuntime{o: ControllerOptions{RequestTimeout: time.Second}, intentIntervals: []intentInterval{{from: now.Add(-500 * time.Millisecond), to: now.Add(-100 * time.Millisecond)}}}
	ctx, cancel := context.WithDeadline(context.Background(), now.Add(50*time.Millisecond))
	defer cancel()
	ctx = context.WithValue(ctx, mutationSlotKey{}, slot)
	if row, ok := b.acquireIntent(ctx); ok || row.Status != "schedule_gap" {
		t.Fatal("parent deadline moved original slot outside freeze")
	}
}

func metricNative(m *campaignMetrics, at int64, r NativeReceipt) {
	if r.CurrentBoot == "" && r.Observation != nil {
		r.CurrentBoot = r.Observation.Boot
	}
	if r.Scenario == SocketLoss && (r.Operation == NativeConfigure || r.Operation == NativeReverse || r.Operation == NativeInject) {
		if r.Nonce == "" {
			r.Nonce = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}
		m.observe(CampaignEvent{Type: "native_dispatch", Scenario: SocketLoss, ElapsedNS: at - 1, Dispatch: &NativeDispatch{r.Operation, r.Lease, r.Nonce}})
	}
	stamp := int64(0)
	if r.Scenario == SocketLoss && (r.Operation == NativeConfigure || r.Operation == NativeReverse || r.Operation == NativeInject) {
		stamp = at - 1
	}
	if r.Scenario == SocketLoss && r.Operation == NativeObserve {
		stamp = at
	}
	m.observe(CampaignEvent{Type: "native", Scenario: r.Scenario, ElapsedNS: at, Native: &r, NativeCapturedNS: stamp})
}

func TestMetricBootEpochRequiresCommittedPreservedReboot(t *testing.T) {
	for _, bad := range []string{"valid", "missing_old_utc", "early_boot", "wrong_old_boot", "missing_commit", "changed_snapshot", "wrong_snapshot_boot", "extra_boot", "regress_after", "arbitrary_after", "early_promotion"} {
		t.Run(bad, func(t *testing.T) {
			m, old := transitionMetrics(t)
			old.ObservedUTC = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
			new := old
			new.ObservedUTC = time.Date(2026, 12, 6, 12, 1, 0, 0, time.UTC).Format(time.RFC3339Nano)
			if bad == "missing_old_utc" {
				old.ObservedUTC = ""
			}
			new.Boot, new.ControlProcess = testDigest("new-boot"), testDigest("new-process")
			new.ControlTask, new.ControlContainer = testDigest("new-task"), testDigest("new-container")
			if bad == "early_boot" {
				m.checkBoot(new.Boot, Reboot)
			}
			r := NativeReceipt{Scenario: Reboot, Operation: NativePrepare, OriginalBoot: old.Boot, Lease: testDigest("lease"), Observation: &old}
			if bad == "wrong_old_boot" {
				r.OriginalBoot = testDigest("foreign-boot")
			}
			metricNative(m, 1, r)
			for _, stage := range []string{"before", "after"} {
				if stage == "after" {
					r.Operation, r.Injected, r.Observation, r.CurrentBoot = NativeInject, true, &new, new.Boot
					metricNative(m, 2, r)
					m.observe(CampaignEvent{Type: "fault", Scenario: Reboot, ElapsedNS: 2, Fault: &CampaignFault{Phase: Injection, Native: &r}})
					m.observe(CampaignEvent{Type: "fault", Scenario: Reboot, ElapsedNS: 2, Fault: &CampaignFault{Phase: Impairment, Native: &r}})
					if bad == "extra_boot" {
						m.checkBoot(testDigest("extra-boot"), Reboot)
					}
					r.Restored = true
					m.observe(CampaignEvent{Type: "fault", Scenario: Reboot, ElapsedNS: 3, Fault: &CampaignFault{Phase: Restoration, Native: &r}})
					if bad == "early_promotion" {
						m.observe(CampaignEvent{Type: "recovery_verified", Scenario: Reboot, ElapsedNS: 4})
					}
				}
				for n := 0; n < 13; n++ {
					o := old
					if stage == "after" {
						o = new
					}
					o.Spec = testDigest(fmt.Sprint("runtime", n))
					s := StateReceipt{Stage: stage, Application: fmt.Sprint("app", n), ID: fixtureUUID, Project: deploymentUUID, Generation: 2, Observed: 2, Replicas: 1, Image: testDigest("image"), Intent: testDigest("intent"), History: testDigest("history"), Runtime: &LabReceipt{Observation: o}}
					if stage == "after" && n == 0 {
						if bad == "changed_snapshot" {
							s.Intent = testDigest("changed")
						}
						if bad == "wrong_snapshot_boot" {
							s.Runtime.Observation.Boot = old.Boot
						}
					}
					m.observe(CampaignEvent{Type: "state", Scenario: Reboot, State: &s})
				}
			}
			if m.baseBoot != old.Boot {
				t.Fatal("boot promoted before commit")
			}
			if bad != "missing_commit" {
				r.Operation, r.Stage = NativeCommit, "committed"
				metricNative(m, 5, r)
			}
			m.observe(CampaignEvent{Type: "recovery_verified", Scenario: Reboot, ElapsedNS: 6})
			if bad == "regress_after" {
				m.checkBoot(old.Boot, BaselineLate)
			}
			if bad == "arbitrary_after" {
				m.checkBoot(testDigest("unplanned"), BaselineLate)
			}
			if bad == "valid" {
				m.checkBoot(new.Boot, BaselineLate)
				if m.invalid || m.baseBoot != new.Boot || !m.reboot.promoted {
					t.Fatal("proved reboot rejected")
				}
			} else if !m.invalid {
				t.Fatal("unproved boot transition accepted", bad)
			}
		})
	}
}

func TestMaintenanceReducerRequiresExactCommandReplacementAndAttachment(t *testing.T) {
	for _, bad := range []string{"valid", "negative_capture", "future_capture", "wrong_lease", "missing_command", "same_process", "same_task", "wrong_mount", "changed_boot", "missing_end", "late_window"} {
		t.Run(bad, func(t *testing.T) {
			m, old := transitionMetrics(t)
			m.caseIdentity[SocketLoss] = old
			r := NativeReceipt{Scenario: SocketLoss, Operation: NativePrepare, Lease: testDigest("lease"), OriginalBoot: old.Boot, OriginalSpec: testDigest("original")}
			metricNative(m, 1, r)
			ref := MaintenanceRef{SocketLoss, r.Lease, relaySetup}
			if bad == "wrong_lease" {
				ref.Lease = testDigest("foreign")
			}
			m.observe(CampaignEvent{Type: "maintenance", Scenario: SocketLoss, ElapsedNS: 2, Maintenance: &CampaignMaintenance{ref, "begin", 2}})
			r.Operation, r.CurrentSpec = NativeConfigure, testDigest("relay-spec")
			if bad != "missing_command" {
				metricNative(m, 4, r)
			}
			new := old
			new.ControlProcess, new.ControlTask, new.ControlContainer = testDigest("new-process"), testDigest("new-task"), testDigest("new-container")
			new.Mount = testDigest("relay-mount")
			if bad == "same_process" {
				new.ControlProcess = old.ControlProcess
			}
			if bad == "same_task" {
				new.ControlTask = old.ControlTask
			}
			if bad == "wrong_mount" {
				new.Mount = hashLab([]byte("/var/run/docker.sock"))
			}
			if bad == "changed_boot" {
				new.Boot = testDigest("new-boot")
			}
			r.Operation, r.Stage, r.Observation = NativeObserve, "configured", &new
			observeAt := int64(5)
			if bad == "late_window" {
				observeAt = int64(121 * time.Second)
			}
			if bad == "negative_capture" || bad == "future_capture" {
				r.CurrentBoot = new.Boot
				stamp := int64(1)
				if bad == "future_capture" {
					stamp = observeAt + 1
				}
				m.observe(CampaignEvent{Type: "native", Scenario: SocketLoss, ElapsedNS: observeAt, Native: &r, NativeCapturedNS: stamp})
			} else {
				metricNative(m, observeAt, r)
			}
			metricNative(m, observeAt+1, r) // A repeated valid proof must not widen the cutoff.
			end := int64(7)
			if bad == "late_window" {
				end = int64(122 * time.Second)
			}
			if bad != "missing_end" {
				m.observe(CampaignEvent{Type: "maintenance", Scenario: SocketLoss, ElapsedNS: end, Maintenance: &CampaignMaintenance{ref, "end", end}})
			}
			s := campaignMetricSample{lane: ResourceLane, at: 4, elapsed: 5, status: "unavailable", captured: 5}
			if bad == "valid" {
				if m.invalid || !m.maintenanceExcluded(s) {
					t.Fatal("narrow proved replacement rejected")
				}
				for _, wrong := range []campaignMetricSample{
					{lane: ResourceLane, at: 2, elapsed: 8, status: "unavailable", maintenance: &ref, captured: 2},
					{lane: ResourceLane, at: 4, elapsed: 5, status: "unavailable"},
					{lane: ResourceLane, at: 6, elapsed: 7, status: "unavailable", maintenance: &ref, captured: 7},
					{lane: ProbeLane, probe: directCanary, at: 3, elapsed: 4, status: "unavailable", maintenance: &ref, captured: 4},
					{lane: ProbeLane, probe: ingressCanary, at: 3, elapsed: 4, status: "unavailable", maintenance: &ref, captured: 4},
				} {
					if m.maintenanceExcluded(wrong) {
						t.Fatal("unattached/outside/canary observation excluded")
					}
				}
			} else if !m.invalid && m.maintenanceExcluded(s) {
				t.Fatal("unproved window accepted", bad)
			}
		})
	}
}

func TestMutationAppLocksHonorAbsoluteDeadline(t *testing.T) {
	for _, stateLock := range []bool{false, true} {
		h := newHTTPController(controllerTestOptions())
		defer h.close()
		a := &controllerApp{}
		h.apps = []*controllerApp{a, {}}
		mu := &a.mutationMu
		if stateLock {
			mu = &a.mu
		}
		mu.Lock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		done := make(chan []ControllerRow, 1)
		go func() { done <- h.execute(ctx, controllerJob{lane: MutationLane, slot: 1}) }()
		select {
		case rows := <-done:
			if len(rows) != 1 || rows[0].Status != "timeout" {
				t.Fatal("lock timeout result", rows)
			}
		case <-time.After(time.Second):
			cancel()
			mu.Unlock()
			t.Fatal("mutation app lock ignored deadline")
		}
		cancel()
		mu.Unlock()
		if h.calls.Load() != 0 {
			t.Fatal("expired mutation performed HTTP work")
		}
	}
}

func TestMaintenanceEvidenceIOCannotBlockDeadlineOrLeaveTags(t *testing.T) {
	b := &campaignRuntime{}
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	c := &campaignNativeCase{b: b, id: SocketLoss, lease: testDigest("lease"), emit: func(CampaignEvent) error { close(entered); <-release; return nil }}
	done := make(chan error, 1)
	go func() { _, err := b.pauseIntent(ctx, c); done <- err }()
	<-entered
	query := make(chan *MaintenanceRef, 1)
	go func() { query <- b.currentMaintenance(true) }()
	select {
	case ref := <-query:
		if ref == nil {
			t.Fatal("begin write hides effective freeze from minute slots")
		}
	case <-time.After(time.Second):
		t.Fatal("metadata mutex held over evidence I/O")
	}
	if row, ok := b.acquireIntent(context.Background()); ok || row.Status != "maintenance_paused" {
		t.Fatal("minute slot waited on begin evidence write")
	}
	cancel()
	if row, ok := b.acquireIntent(ctx); ok || row.Status != "cancelled" {
		t.Fatal("cancel blocked by stalled evidence")
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("cancelled freeze published")
	}
	if !b.intentGate.TryLock() {
		t.Fatal("failed freeze leaked gate")
	}
	b.intentGate.Unlock()
	if b.currentMaintenance(true) != nil {
		t.Fatal("failed freeze left active state")
	}
	c.clearMaintenance(relaySetup)
	if b.currentMaintenance(false) != nil {
		t.Fatal("aborted turnover kept tag")
	}
}

func TestPendingBootRejectsFreshRegressionButAllowsSignedOlderObservation(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		m, old := transitionMetrics(t)
		m.reboot = &metricReboot{injected: true, boots: map[string]bool{}}
		at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		m.checkBootAt(testDigest("new"), Reboot, at.Format(time.RFC3339Nano))
		oldAt := at.Add(time.Second)
		if delayed {
			oldAt = at.Add(-time.Second)
		}
		m.checkBootAt(old.Boot, "", oldAt.Format(time.RFC3339Nano))
		if m.invalid == delayed {
			t.Fatal("freshness distinction wrong", delayed)
		}
	}
}

func TestFrozenMutationIsOnTimeTypedSlotNotDelayedSuccess(t *testing.T) {
	b := &campaignRuntime{}
	b.intentGate.Lock()
	ref := MaintenanceRef{SocketLoss, testDigest("lease"), intentFreeze}
	b.intentMaintenance = &ref
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	rows := b.sample(ctx, controllerJob{lane: MutationLane})
	if time.Since(start) > 100*time.Millisecond || len(rows) != 1 || rows[0].Status != "maintenance_paused" || !validControllerRow(rows[0]) || rows[0].HTTP != 0 {
		t.Fatal("frozen slot waited or fabricated success", rows)
	}
	b.intentGate.Unlock()
	m, _ := transitionMetrics(t)
	w := &maintenanceWindow{ref: ref, from: 1, to: int64(80 * time.Second), closed: true, command: true}
	m.maintenance[ref] = w
	s := campaignMetricSample{lane: MutationLane, at: int64(time.Minute), elapsed: int64(time.Minute + time.Millisecond), status: "maintenance_paused", maintenance: &ref, captured: int64(time.Minute + time.Millisecond)}
	if !m.maintenanceExcluded(s) {
		t.Fatal("on-time paused slot not accounted for")
	}
	s.elapsed = int64(103 * time.Second)
	if m.maintenanceExcluded(s) {
		t.Fatal("late backfill accepted")
	}
	s.elapsed = int64(time.Minute + time.Millisecond)
	s.status = "mutation_accepted"
	if m.maintenanceExcluded(s) {
		t.Fatal("actual mutation hidden by freeze")
	}
	m.samples = []campaignMetricSample{s}
	if err := m.evaluate(); err == nil || err.Error() != "campaign_frozen_mutation_backfilled" {
		t.Fatal("reader counted a successful backfill", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if row, ok := b.acquireIntent(ctx); ok || row.Status != "cancelled" {
		t.Fatal("cancel ignored")
	}
}

func TestDelayedMutationWorkerCannotExecuteAfterThaw(t *testing.T) {
	now := time.Now()
	b := &campaignRuntime{o: ControllerOptions{RequestTimeout: time.Second}, intentIntervals: []intentInterval{{from: now.Add(-2 * time.Second), to: now.Add(-100 * time.Millisecond)}}}
	ctx, cancel := context.WithDeadline(context.Background(), now.Add(500*time.Millisecond))
	defer cancel()
	ctx = context.WithValue(ctx, mutationSlotKey{}, now.Add(-500*time.Millisecond))
	row, ok := b.acquireIntent(ctx)
	if ok || row.Status != "schedule_gap" {
		t.Fatal("late frozen slot admitted mutation after thaw")
	}
}

func TestSocketImpairmentDoesNotCoverPreparationOrDirectTurnover(t *testing.T) {
	m, _ := transitionMetrics(t)
	m.faults = []campaignImpairment{{scenario: SocketLoss, from: 100, to: 200, recovered: 300, closed: 500}}
	for _, at := range []int64{99, 100, 250, 301, 499} {
		s := campaignMetricSample{lane: ProbeLane, probe: ReadyProbe, at: at, elapsed: at}
		if m.excluded(s) != (at >= 100 && at <= 300) {
			t.Fatal("socket outage leaks into turnover", at)
		}
		s.lane, s.probe = ResourceLane, ""
		if m.excluded(s) {
			t.Fatal("same-process socket loss hides missing host resources")
		}
	}
}

type overdueIntentContext struct{ context.Context }

func (overdueIntentContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }

func TestIntentSlotRejectsOverdueContextWithoutTimerDelivery(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		b := &campaignRuntime{}
		if frozen {
			b.intentGate.Lock()
			b.intentMaintenance = &MaintenanceRef{SocketLoss, testDigest("lease"), intentFreeze}
		}
		row, acquired := b.acquireIntent(overdueIntentContext{context.Background()})
		if acquired || row.Status != "cancelled" {
			t.Fatal("late slot admitted without timer delivery")
		}
		if frozen {
			b.intentGate.Unlock()
		}
		if !b.intentGate.TryLock() {
			t.Fatal("late acquisition leaked reader lock")
		}
		b.intentGate.Unlock()
	}
}

func TestTurnoverDoesNotHideInvalidResourceOrProcessEvidence(t *testing.T) {
	for _, bad := range []string{"invalid", "oom", "restart", "unknown_process"} {
		m, _ := transitionMetrics(t)
		ref := MaintenanceRef{SocketLoss, testDigest("lease"), relaySetup}
		m.maintenance[ref] = &maintenanceWindow{ref: ref, from: 1, to: 5, closed: true, command: true, observed: true}
		r := testCampaignResource()
		s := campaignMetricSample{lane: ResourceLane, at: 3, elapsed: 4, status: "resource_sample", resource: r, maintenance: &ref, captured: 4}
		if bad == "invalid" {
			s.resource = nil
			s.status = "invalid"
		}
		if bad == "oom" {
			r.OOMKilled = true
		}
		if bad == "restart" {
			r.Restarts = 1
		}
		if bad == "unknown_process" {
			r.Process = testDigest("unplanned")
		}
		if m.resourceStability([]campaignMetricSample{s}) == nil {
			t.Fatal("turnover hid resource invariant", bad)
		}
	}
}

func TestPendingBootRechecksOldObservationWhenNewCutoffMovesEarlier(t *testing.T) {
	m, old := transitionMetrics(t)
	m.reboot = &metricReboot{injected: true, boots: map[string]bool{}}
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m.checkBootAt(testDigest("new"), Reboot, at.Add(2*time.Minute).Format(time.RFC3339Nano))
	m.checkBootAt(old.Boot, "", at.Add(time.Minute).Format(time.RFC3339Nano))
	if m.invalid {
		t.Fatal("legitimately delayed receipt rejected before earlier cutoff")
	}
	m.checkBootAt(testDigest("new"), Reboot, at.Format(time.RFC3339Nano))
	if !m.invalid {
		t.Fatal("old-boot regression escaped after cutoff moved")
	}
}

func TestPublicProbeTagsAreCapturedIndividually(t *testing.T) {
	b := &campaignRuntime{campaignStart: time.Now()}
	f := &controllerFixtureAPI{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handle(w, r)
	}))
	defer server.Close()
	o := controllerTestOptions()
	o.BaseURL = server.URL
	h := newHTTPController(o)
	defer h.close()
	rows := h.execute(withObservationCapture(context.Background(), ProbeLane, b.annotateTurnoverRow), controllerJob{lane: ProbeLane})
	if len(rows) != 3 || rows[0].MaintenanceCapturedNS <= 0 || rows[1].MaintenanceCapturedNS <= rows[0].MaintenanceCapturedNS || rows[2].MaintenanceCapturedNS <= rows[1].MaintenanceCapturedNS || rows[0].Maintenance != nil || rows[1].Maintenance != nil || rows[2].Maintenance != nil {
		t.Fatal("batch reused the last probe's tag", rows)
	}
}

func TestProbeCapturePrecedesEvidenceObserverSideEffects(t *testing.T) {
	b := &campaignRuntime{campaignStart: time.Now()}
	var callbackAt int64
	f := &controllerFixtureAPI{}
	server := httptest.NewServer(http.HandlerFunc(f.handle))
	defer server.Close()
	o := controllerTestOptions()
	o.BaseURL = server.URL
	h := newHTTPController(o)
	defer h.close()
	h.setObserver(func(_, path string, _ []byte, _, _, _ string, _ apiResponse) error {
		if path == "/api/v1/live" {
			callbackAt = int64(time.Since(b.campaignStart))
			time.Sleep(time.Millisecond)
		}
		return nil
	})
	ctx := withObservationCapture(context.Background(), ProbeLane, b.annotateTurnoverRow)
	rows := h.execute(ctx, controllerJob{lane: ProbeLane})
	if len(rows) != 3 || rows[0].MaintenanceCapturedNS <= 0 || rows[0].MaintenanceCapturedNS > callbackAt {
		t.Fatal("evidence observer retroactively tagged an earlier observation", rows)
	}
}

func TestFailedMaintenanceKeepsMutationsFrozen(t *testing.T) {
	for _, committed := range []bool{false, true} {
		b := &campaignRuntime{http: &httpController{}}
		c := &campaignNativeCase{b: b, id: Restore, lease: testDigest("lease"), emit: func(CampaignEvent) error { return nil }}
		resume, err := b.pauseIntent(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		c.committed, c.recovered = committed, committed
		resume()
		_, open := b.acquireIntent(context.Background())
		if open != committed {
			t.Error("mutation lane after a fault", "committed", committed, "open", open)
		}
	}
}
