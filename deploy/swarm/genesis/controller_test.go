package genesis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCampaignInventoryScheduleAndFaultWindows(t *testing.T) {
	r := ControllerReadiness()
	if len(r.Hooks) != 17 || len(r.MissingHooks) != 17 || len(r.MissingGates) < 10 || r.Qualification != NotQualified || r.End != "preflight_refused" {
		t.Fatal("incomplete preflight inventory")
	}
	coverage := map[CheckID]int{}
	lastEnd := int64(0)
	for _, a := range CampaignSchedule() {
		if a.AtNS < lastEnd || a.BudgetNS <= 0 || a.AtNS+a.BudgetNS > MinimumDurationNS {
			t.Fatal("overlapping/unbounded schedule")
		}
		lastEnd = a.AtNS + a.BudgetNS
		for _, c := range a.Checks {
			coverage[c]++
		}
	}
	for _, req := range requirements {
		for _, c := range req.checks {
			if coverage[c] != 1 {
				t.Fatal("missing/duplicate scheduled check", c)
			}
		}
	}
	r.Hooks[0].Checks[0] = "weakened"
	if ControllerReadiness().Hooks[0].Checks[0] == "weakened" {
		t.Fatal("mutable inventory")
	}
	var faults faultWindows
	a := CampaignSchedule()[4]
	other := CampaignSchedule()[5]
	if faults.advance(a, Impairment, time.Duration(a.AtNS)) || faults.advance(a, Injection, time.Duration(a.AtNS)-1) || !faults.advance(a, Injection, time.Duration(a.AtNS)) || faults.advance(other, Injection, time.Duration(other.AtNS)) || faults.advance(a, Restoration, time.Duration(a.AtNS)+time.Second) {
		t.Fatal("fault guard failed")
	}
	if !faults.advance(a, Impairment, time.Duration(a.AtNS)+time.Second) || !faults.advance(a, Restoration, time.Duration(a.AtNS)+2*time.Second) || faults.active != nil || len(faults.history) != 1 || faults.advance(a, Restoration, time.Duration(a.AtNS)+3*time.Second) {
		t.Fatal("fault receipt order")
	}
	if faults.advance(other, Injection, time.Duration(other.AtNS+other.BudgetNS)) {
		t.Fatal("expired fault window admitted")
	}
}

func TestSchedulerVirtualTimeAbsoluteDeadlinesAndBusyGaps(t *testing.T) {
	if !controllerClockConsistent(0, int64(time.Hour), time.Hour) || controllerClockConsistent(0, int64(2*time.Hour), time.Hour) || controllerClockConsistent(0, 0, time.Hour) {
		t.Fatal("clock jump/suspend was stitched")
	}
	s := newControllerSchedule(24*time.Hour, CampaignSchedule())
	jobs, gaps := s.advance(0)
	if len(jobs) != 3 || len(gaps) != 0 {
		t.Fatal("initial jobs")
	}
	jobs, gaps = s.advance(5 * time.Second)
	if len(jobs) != 0 || len(gaps) != 6 {
		t.Fatal("busy lanes not recorded", len(jobs), len(gaps))
	}
	s.finish(controllerJob{lane: ReadLane})
	s.finish(controllerJob{lane: ProbeLane})
	jobs, gaps = s.advance(6 * time.Second)
	if len(jobs) != 1 || jobs[0].at != 6*time.Second || jobs[0].lane != ReadLane || len(gaps) != 0 || s.wake() != 7*time.Second {
		t.Fatal("completion shifted schedule")
	}
	s = newControllerSchedule(24*time.Hour, CampaignSchedule())
	_, gaps = s.advance(24 * time.Hour)
	counts := map[ControllerLane]int{}
	for _, g := range gaps {
		counts[g.lane]++
	}
	if counts[ReadLane] != 91200 || counts[ProbeLane] != 17280 || counts[MutationLane] != 1439 || counts[ScenarioLane] != 17 {
		t.Fatal("frozen workload counts", counts)
	}
	if s.wake() != 24*time.Hour {
		t.Fatal("schedule extended after end")
	}
}

type fakeControllerBackend struct {
	mode     string
	prepared atomic.Bool
}

func (b *fakeControllerBackend) prepare(ctx context.Context, _ string, _ func(ControllerRow) error) error {
	b.prepared.Store(true)
	if b.mode == "prepare" {
		return errors.New("private-error")
	}
	return nil
}
func (*fakeControllerBackend) close() {}
func (*fakeControllerBackend) streams(context.Context, func(ControllerRow) error) func() bool {
	return func() bool { return true }
}
func (b *fakeControllerBackend) execute(ctx context.Context, j controllerJob) []ControllerRow {
	if b.mode == "block" {
		<-ctx.Done()
		return []ControllerRow{{Lane: j.lane, Status: "cancelled"}}
	}
	if b.mode == "drain_identity" {
		<-ctx.Done()
		time.Sleep(5 * time.Millisecond)
		return []ControllerRow{{Lane: j.lane, Status: "identity_mismatch"}}
	}
	if b.mode == "empty" {
		return nil
	}
	if b.mode == "identity" {
		return []ControllerRow{{Lane: j.lane, Status: "identity_mismatch"}}
	}
	if b.mode == "unsafe_identity" {
		return []ControllerRow{{Lane: j.lane, Status: "identity_mismatch", Identity: "private-invalid-identity", Generation: -1}}
	}
	if j.lane == ProbeLane {
		return []ControllerRow{{Lane: ProbeLane, Probe: LiveProbe, Status: "healthy"}, {Lane: ProbeLane, Probe: ReadyProbe, Status: "healthy"}, {Lane: ProbeLane, Probe: VersionProbe, Status: "healthy"}}
	}
	if j.lane == ScenarioLane {
		rows := []ControllerRow{}
		for _, c := range j.action.Checks {
			rows = append(rows, ControllerRow{Lane: ScenarioLane, Scenario: j.action.Scenario, Check: c, Status: "healthy"})
		}
		return append(rows, ControllerRow{Lane: ScenarioLane, Scenario: j.action.Scenario, Status: "replay_completed"})
	}
	return []ControllerRow{{Lane: j.lane, Status: "healthy"}}
}

func controllerTestOptions() ControllerOptions {
	o := replayOptions("http://127.0.0.1:1")
	return ControllerOptions{Mode: ControllerRehearsal, Disposable: true, BaseURL: o.BaseURL, TargetPlatform: o.TargetPlatform, Expected: o.Expected, Credential: o.Credential, FixtureImage: o.Image, CandidateManifest: testDigest("candidate"), Duration: 30 * time.Second, RequestTimeout: time.Second}
}

func TestControllerCampaignRefusesBeforeTargetOrOutput(t *testing.T) {
	for _, mode := range []ControllerMode{ControllerCampaign, ControllerPreflight} {
		o := controllerTestOptions()
		o.Mode = mode
		var out bytes.Buffer
		r := RunController(context.Background(), o, &out)
		if r.End != "preflight_refused" || r.RunID != "" || out.Len() != 0 || r.Qualification != NotQualified {
			t.Fatal("campaign started with missing gates")
		}
	}
	for _, mutate := range []func(*ControllerOptions){func(o *ControllerOptions) { o.Duration = 24 * time.Hour }, func(o *ControllerOptions) { o.Disposable = false }, func(o *ControllerOptions) { o.BaseURL = "http://example.com:80" }, func(o *ControllerOptions) { o.Credential = Credential{} }, func(o *ControllerOptions) { o.CandidateManifest = "unknown" }, func(o *ControllerOptions) { o.FixtureImage = "fixture:latest" }} {
		o := controllerTestOptions()
		mutate(&o)
		var out bytes.Buffer
		if r := RunController(context.Background(), o, &out); r.End != "configuration_invalid" || out.Len() != 0 {
			t.Fatal("invalid controller config accepted")
		}
	}
}

func TestControllerRunsNoStitchingAndDetectsFailureCancellation(t *testing.T) {
	for _, mode := range []string{"healthy", "empty", "identity", "unsafe_identity", "drain_identity", "block", "prepare", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			o := controllerTestOptions()
			o.Duration = 80 * time.Millisecond // internal scheduler seam, not a CLI setting
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancel" {
				time.AfterFunc(10*time.Millisecond, cancel)
				o.Duration = 30 * time.Second
			}
			var out bytes.Buffer
			b := &fakeControllerBackend{mode: mode}
			start := time.Now()
			r := runController(ctx, o, b, &out)
			if r.Qualification != NotQualified || r.ElapsedNS >= MinimumDurationNS || time.Since(start) > time.Second || !b.prepared.Load() {
				t.Fatal("unbounded or false qualification")
			}
			if mode == "healthy" && r.End != "rehearsal_completed" {
				t.Fatal("healthy rehearsal failed", r.End)
			}
			if mode != "healthy" && r.End == "rehearsal_completed" {
				t.Fatal("failure concealed", mode)
			}
			if (mode == "identity" || mode == "unsafe_identity" || mode == "drain_identity") && (!r.RecordedFailure || r.End != "assertion_failed") {
				t.Fatal("product failure lost")
			}
			if mode == "cancel" && r.End != "cancelled" {
				t.Fatal("cancellation concealed")
			}
			if strings.Contains(out.String(), "private-error") {
				t.Fatal("raw error leaked")
			}
			if strings.Contains(out.String(), "private-invalid-identity") {
				t.Fatal("unsafe failed metadata leaked")
			}
			if mode != "prepare" {
				assertControllerChain(t, out.Bytes(), r.RunID)
			}
		})
	}
}

func assertControllerChain(t *testing.T, data []byte, run string) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	var manifest json.RawMessage
	if decoder.Decode(&manifest) != nil {
		t.Fatal("manifest absent")
	}
	sum := sha256.Sum256(manifest)
	previous := "sha256:" + hex.EncodeToString(sum[:])
	var sequence uint64
	var elapsed int64
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal("invalid JSONL")
		}
		var envelope struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &envelope)
		if envelope.Type == "summary" {
			break
		}
		var row ControllerRow
		if json.Unmarshal(raw, &row) != nil || row.RunID != run || row.Sequence != sequence+1 || row.Previous != previous || row.ElapsedNS < elapsed {
			t.Fatal("broken evidence chain")
		}
		sequence++
		elapsed = row.ElapsedNS
		hash := sha256.Sum256(raw)
		previous = "sha256:" + hex.EncodeToString(hash[:])
	}
}

func TestControllerEvidenceRejectsRawFieldsAndShortWrites(t *testing.T) {
	for _, r := range []ControllerRow{{Lane: ReadLane, Status: "private-error"}, {Lane: ReadLane, Status: "healthy", Identity: "private-token"}, {Lane: ScenarioLane, Scenario: SocketLoss, Check: UpstreamAccepted, Status: "healthy"}, {Lane: ReadLane, Status: "healthy", ElapsedNS: 123}, {Lane: ReadLane, Status: "healthy", Fixture: "/private/path"}} {
		var out bytes.Buffer
		s := controllerSink{writer: &out}
		if s.emit(r) == nil || out.Len() != 0 {
			t.Fatal("unsafe evidence accepted")
		}
	}
	s := controllerSink{writer: shortControllerWriter{}}
	if s.emit(ControllerRow{Lane: ReadLane, Status: "healthy"}) == nil || !s.failed {
		t.Fatal("short write ignored")
	}
	s = controllerSink{writer: io.Discard, closed: true}
	if s.emit(ControllerRow{Lane: ReadLane, Status: "healthy"}) == nil {
		t.Fatal("post-summary append accepted")
	}
}

type shortControllerWriter struct{}

func (shortControllerWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }
