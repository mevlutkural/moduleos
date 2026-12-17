package genesis

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sync"
	"time"
)

type controllerBackend interface {
	prepare(context.Context, string, func(ControllerRow) error) error
	execute(context.Context, controllerJob) []ControllerRow
	streams(context.Context, func(ControllerRow) error) func() bool
	close()
}

type controllerManifest struct {
	Schema            string         `json:"schema"`
	Type              string         `json:"type"`
	RunID             string         `json:"run_id"`
	Mode              ControllerMode `json:"mode"`
	Expected          ExpectedBuild  `json:"expected"`
	TargetPlatform    Platform       `json:"target_platform"`
	CandidateManifest string         `json:"candidate_manifest"`
	FixtureManifest   string         `json:"fixture_manifest"`
	DurationNS        int64          `json:"duration_ns"`
	Projects          int            `json:"projects"`
	Applications      int            `json:"applications"`
	CreatedUTC        string         `json:"created_utc"`
}

var controllerFixture = regexp.MustCompile(`^genesis-[a-f0-9]{16}(?:-p[0-3](?:a[0-2])?)?$|^genesis-replay-[a-f0-9]{24}$`)

type controllerSink struct {
	mu                      sync.Mutex
	writer                  io.Writer
	run, manifest, previous string
	sequence                uint64
	bytes                   int
	start                   time.Time
	failed                  bool
	closed                  bool
}

func (s *controllerSink) encode(value any) error {
	b, err := json.Marshal(value)
	if err != nil || s.bytes+len(b)+1 > 256<<20 {
		s.failed = true
		return errors.New("controller_output_failed")
	}
	b = append(b, '\n')
	n, err := s.writer.Write(b)
	s.bytes += n
	if err != nil || n != len(b) {
		s.failed = true
		return errors.New("controller_output_failed")
	}
	return nil
}

func (s *controllerSink) emit(row ControllerRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("controller_output_closed")
	}
	if s.failed || s.sequence >= 500000 || !validControllerRow(row) {
		s.failed = true
		return errors.New("controller_evidence_invalid")
	}
	row.Schema, row.Type, row.RunID, row.Manifest = ControllerVersion, "sample", s.run, s.manifest
	row.Phase = "preparation"
	if !s.start.IsZero() {
		row.Phase = "running"
		row.ElapsedNS = int64(time.Since(s.start))
	}
	s.sequence++
	row.Sequence = s.sequence
	row.Previous = s.previous
	if err := s.encode(row); err != nil {
		return err
	}
	b, _ := json.Marshal(row)
	h := sha256.Sum256(b)
	s.previous = "sha256:" + hex.EncodeToString(h[:])
	return nil
}

func validControllerRow(r ControllerRow) bool {
	if r.Maintenance != nil && (r.Maintenance.Phase != intentFreeze || r.Status != "maintenance_paused") {
		return false
	}
	if r.MaintenanceCapturedNS < 0 {
		return false
	}
	if r.Diagnostic != "" {
		switch r.Lane {
		case StreamLane:
			if r.Status != "invalid_response" || !validStreamDiagnostic(r.Diagnostic) {
				return false
			}
		case ResourceLane:
			if r.Status != "identity_mismatch" || !resourceIdentityReason(r.Diagnostic) {
				return false
			}
		default:
			return false
		}
	}
	if r.Maintenance != nil && (!r.Maintenance.valid() || (r.Lane != ReadLane && r.Lane != ProbeLane && r.Lane != ResourceLane && r.Lane != StreamLane && r.Lane != MutationLane) || (r.Lane == ProbeLane && (r.Probe == directCanary || r.Probe == ingressCanary))) {
		return false
	}
	if r.Status == "maintenance_paused" {
		return r.Lane == MutationLane && r.Maintenance != nil && r.Maintenance.valid() && r.Maintenance.Phase == intentFreeze && r.Scenario == "" && r.Probe == "" && r.HTTP == 0 && r.LatencyNS == 0 && r.Resources == nil && r.ResourceReceipt == nil && r.Generation == 0 && r.ObservedGeneration == 0 && r.Identity == "" && r.DeploymentID == "" && r.Count == 0 && !r.ClientEOF && r.Check == "" && r.Fixture == "" && r.ElapsedNS == 0 && r.ScheduledNS >= 0
	}
	if r.ResourceReceipt != nil && (r.Lane != ResourceLane || r.Status != "resource_sample" || r.ResourceReceipt.Action != LabResources || r.ResourceReceipt.Status != "observed" || !validLabObservation(r.ResourceReceipt.Observation)) {
		return false
	}
	switch r.Lane {
	case ReadLane, ProbeLane, MutationLane, ScenarioLane, SetupLane, StreamLane, ResourceLane:
	default:
		return false
	}
	if r.Resources != nil && (r.Lane != ResourceLane || r.Status != "resource_sample" || !r.Resources.valid()) {
		return false
	}
	if r.Lane == ResourceLane {
		switch r.Status {
		case "resource_sample", "unavailable", "timeout", "cancelled", "invalid", "identity_mismatch", "failed":
		default:
			return false
		}
		if r.Probe != "" || r.Scenario != "" || r.Check != "" {
			return false
		}
	}
	if r.ElapsedNS != 0 || r.ScheduledNS < 0 || r.LatencyNS < 0 || r.Generation < 0 || r.ObservedGeneration < 0 || r.HTTP < 0 || r.HTTP > 599 || (r.Identity != "" && !uuidText.MatchString(r.Identity)) || (r.DeploymentID != "" && !uuidText.MatchString(r.DeploymentID)) || (r.Fixture != "" && !controllerFixture.MatchString(r.Fixture)) {
		return false
	}
	if r.Scenario != "" {
		if _, ok := RequiredChecks()[r.Scenario]; !ok {
			return false
		}
	}
	if r.Check != "" {
		found := false
		for _, c := range RequiredChecks()[r.Scenario] {
			found = found || c == r.Check
		}
		if !found {
			return false
		}
	}
	if r.Probe != "" && r.Probe != LiveProbe && r.Probe != ReadyProbe && r.Probe != VersionProbe && r.Probe != directCanary && r.Probe != ingressCanary {
		return false
	}
	switch r.Status {
	case "fixture_intent", "fixture_retained", "healthy", "not_ready", "unavailable", "timeout", "invalid_response", "identity_mismatch", "schedule_gap", "cancelled", "mutation_accepted", "replay_completed", "failed", "invalid", "stream_open", "stream_closed", "stream_frames", "rehearsal_started", "rehearsal_completed", "resource_sample":
		if r.Status == "resource_sample" {
			return r.Lane == ResourceLane && r.Resources != nil && r.Resources.valid()
		}
		return true
	}
	return false
}

func resourceIdentityReason(reason string) bool {
	switch reason {
	case "candidate_mismatch", "owner_mismatch", "engine_mismatch", "platform_mismatch":
		return true
	}
	return false
}

func validControllerOptions(o ControllerOptions) bool {
	_, _, err := (ObserverOptions{BaseURL: o.BaseURL, TargetPlatform: o.TargetPlatform, Expected: o.Expected, Duration: time.Second, Interval: time.Second, RequestTimeout: o.RequestTimeout}).validate()
	return err == nil && o.Mode == ControllerRehearsal && o.Disposable && len(o.Credential.value) >= 32 && digest.MatchString(o.CandidateManifest) && len(o.FixtureImage) <= 255 && pinnedImage.MatchString(o.FixtureImage) && o.Duration >= 30*time.Second && o.Duration <= 30*time.Minute
}

// RunController never starts a campaign with missing adapters/gates. The live
// rehearsal has real HTTP workload, concurrent sampling/SSE and one real case.
// It has no resume option and can never return qualification or release PASS.
func RunController(ctx context.Context, o ControllerOptions, output io.Writer) ControllerReport {
	r := ControllerReadiness()
	if o.Mode.Integrated() {
		full := RunCampaign(ctx, o, output)
		r.Schema = full.Schema
		r.Mode = full.Mode
		r.End = full.End
		r.RunID = full.RunID
		r.Qualification = full.Qualification
		r.ElapsedNS = full.ElapsedNS
		r.Rows = full.Events
		r.RecordedFailure = full.RecordedFailure
		r.MissingHooks = full.MissingHooks
		r.MissingGates = full.MissingGates
		r.MissingInputs = full.MissingInputs
		return r
	}
	if o.Mode == ControllerPreflight {
		r.Mode = o.Mode
		return r
	}
	if o.Mode == ControllerRehearsal {
		r.Mode = ControllerRehearsal
	}
	if ctx == nil || output == nil || !validControllerOptions(o) {
		r.End = "configuration_invalid"
		return r
	}
	b := newHTTPController(o)
	defer b.close()
	return runController(ctx, o, b, output)
}

func runController(parent context.Context, o ControllerOptions, b controllerBackend, output io.Writer) (r ControllerReport) {
	r = ControllerReadiness()
	r.Mode = ControllerRehearsal
	r.Expected = o.Expected
	r.TargetPlatform = o.TargetPlatform
	r.CandidateManifest = o.CandidateManifest
	r.End = "preparation_failed"
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return r
	}
	r.RunID = "genesis-" + hex.EncodeToString(entropy[:])
	m := controllerManifest{ControllerVersion, "manifest", r.RunID, ControllerRehearsal, o.Expected, o.TargetPlatform, o.CandidateManifest, imageDigest(o.FixtureImage), int64(o.Duration), 1, 2, time.Now().UTC().Format(time.RFC3339Nano)}
	data, _ := json.Marshal(m)
	sum := sha256.Sum256(data)
	sink := &controllerSink{writer: output, run: r.RunID, manifest: "sha256:" + hex.EncodeToString(sum[:]), previous: "sha256:" + hex.EncodeToString(sum[:])}
	if sink.encode(m) != nil {
		r.End = "output_failed"
		return r
	}
	prep := time.Now()
	prepCtx, stop := context.WithTimeout(parent, 3*time.Minute)
	err := b.prepare(prepCtx, r.RunID, sink.emit)
	stop()
	r.PreparationNS = int64(time.Since(prep))
	if err != nil {
		r.Rows = sink.sequence
		return r
	}
	start := time.Now()
	sink.start = start
	ctx, cancel := context.WithDeadline(parent, start.Add(o.Duration))
	defer cancel()
	emit := func(row ControllerRow) error {
		if err := sink.emit(row); err != nil {
			cancel()
			return err
		}
		return nil
	}
	if emit(ControllerRow{Lane: SetupLane, Status: "rehearsal_started"}) != nil {
		r.End = "output_failed"
		return r
	}
	streamsDone := b.streams(ctx, emit)
	action := ScheduledAction{LostResponse, int64(o.Duration / 3), int64(o.Duration - o.Duration/3 - min(time.Second, o.Duration/10)), true, append([]CheckID(nil), RequiredChecks()[LostResponse]...)}
	schedule := newControllerSchedule(o.Duration, []ScheduledAction{action})
	totals := map[ControllerLane]*LaneTotals{}
	for _, lane := range []ControllerLane{ReadLane, ProbeLane, MutationLane, ScenarioLane} {
		totals[lane] = &LaneTotals{Lane: lane}
	}
	type completed struct {
		job  controllerJob
		rows []ControllerRow
	}
	results := make(chan completed, 4)
	active := 0
	bad := false
	collect := func(done completed) {
		active--
		schedule.finish(done.job)
		t := totals[done.job.lane]
		t.Completed++
		for _, row := range done.rows {
			if row.Lane == done.job.lane && (row.Status == "failed" || row.Status == "identity_mismatch") {
				r.RecordedFailure = true
				cancel()
			}
		}
		if !validControllerJobRows(done.job, done.rows) {
			safe := []ControllerRow{}
			for _, row := range done.rows {
				if row.Lane == done.job.lane && validControllerRow(row) {
					safe = append(safe, row)
				} else if row.Lane == done.job.lane && (row.Status == "failed" || row.Status == "identity_mismatch") {
					safe = append(safe, ControllerRow{Lane: done.job.lane, Status: row.Status})
				}
			}
			done.rows = append(safe, ControllerRow{Lane: done.job.lane, Status: "invalid"})
		}
		for _, row := range done.rows {
			row.ScheduledNS = int64(done.job.at)
			if row.Status != "healthy" && row.Status != "mutation_accepted" && row.Status != "replay_completed" {
				t.Errors++
				bad = true
			}
			if row.Status == "failed" || row.Status == "identity_mismatch" {
				r.RecordedFailure = true
				cancel()
			}
			_ = emit(row)
		}
	}
	r.End = "rehearsal_completed"
	for ctx.Err() == nil {
		now := time.Since(start)
		if !controllerClockConsistent(start.UnixNano(), time.Now().UnixNano(), now) {
			r.End = "clock_invalid"
			bad = true
			_ = emit(ControllerRow{Lane: SetupLane, Status: "invalid"})
			cancel()
			break
		}
		jobs, gaps := schedule.advance(now)
		for _, j := range gaps {
			totals[j.lane].Scheduled++
			totals[j.lane].Gaps++
			bad = true
			_ = emit(ControllerRow{Lane: j.lane, Scenario: j.action.Scenario, ScheduledNS: int64(j.at), Status: "schedule_gap"})
		}
		for _, j := range jobs {
			totals[j.lane].Scheduled++
			active++
			go func(j controllerJob) {
				jobCtx := ctx
				stop := func() {}
				if j.lane == ScenarioLane {
					jobCtx, stop = context.WithDeadline(ctx, start.Add(j.at+j.budget))
				}
				defer stop()
				rows := b.execute(jobCtx, j)
				results <- completed{j, rows}
			}(j)
		}
		wait := max(time.Duration(0), start.Add(schedule.wake()).Sub(time.Now()))
		timer := time.NewTimer(wait)
		select {
		case done := <-results:
			timer.Stop()
			collect(done)
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	if !controllerClockConsistent(start.UnixNano(), time.Now().UnixNano(), time.Since(start)) {
		r.End = "clock_invalid"
		bad = true
		_ = emit(ControllerRow{Lane: SetupLane, Status: "invalid"})
	}
	if parent.Err() != nil {
		r.End = "cancelled"
		bad = true
	}
	if r.RecordedFailure {
		r.End = "assertion_failed"
	}
	// Never backfill healthy samples or continue the schedule after cancellation.
	pending, gaps := schedule.advance(min(time.Since(start), o.Duration))
	gaps = append(gaps, pending...)
	for _, j := range gaps {
		totals[j.lane].Scheduled++
		totals[j.lane].Gaps++
		bad = true
		_ = emit(ControllerRow{Lane: j.lane, Scenario: j.action.Scenario, ScheduledNS: int64(j.at), Status: "schedule_gap"})
	}
	cancel()
	drain := time.NewTimer(3 * time.Second)
	for active > 0 {
		select {
		case done := <-results:
			collect(done)
		case <-drain.C:
			r.End = "drain_failed"
			bad = true
			active = 0
		}
	}
	drain.Stop()
	if !streamsDone() {
		bad = true
	}
	if !controllerClockConsistent(start.UnixNano(), time.Now().UnixNano(), time.Since(start)) {
		r.End = "clock_invalid"
		bad = true
		_ = emit(ControllerRow{Lane: SetupLane, Status: "invalid"})
	}
	if r.RecordedFailure {
		r.End = "assertion_failed"
	}
	if bad && r.End == "rehearsal_completed" {
		r.End = "observations_failed"
	}
	if r.End == "rehearsal_completed" {
		_ = emit(ControllerRow{Lane: SetupLane, Status: "rehearsal_completed"})
	}
	r.ElapsedNS = int64(time.Since(start))
	for _, lane := range []ControllerLane{ReadLane, ProbeLane, MutationLane, ScenarioLane} {
		r.Stats = append(r.Stats, *totals[lane])
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.closed = true
	r.Rows = sink.sequence
	if sink.failed {
		r.End = "output_failed"
		return r
	}
	if sink.encode(struct {
		Type   string           `json:"type"`
		Report ControllerReport `json:"report"`
	}{"summary", r}) != nil {
		r.End = "output_failed"
	}
	return r
}

func controllerClockConsistent(startWall, nowWall int64, elapsed time.Duration) bool {
	delta := nowWall - startWall - int64(elapsed)
	return delta >= -int64(time.Second) && delta <= int64(time.Second)
}

func validControllerJobRows(j controllerJob, rows []ControllerRow) bool {
	for _, r := range rows {
		if r.Lane != j.lane || !validControllerRow(r) {
			return false
		}
	}
	switch j.lane {
	case ResourceLane:
		return len(rows) == 1 && rows[0].Probe == "" && rows[0].Scenario == "" && rows[0].Check == ""
	case ReadLane, MutationLane:
		return len(rows) == 1 && rows[0].Probe == "" && rows[0].Scenario == "" && rows[0].Check == ""
	case ProbeLane:
		return len(rows) == 3 && rows[0].Probe == LiveProbe && rows[1].Probe == ReadyProbe && rows[2].Probe == VersionProbe
	case ScenarioLane:
		if len(rows) != len(j.action.Checks)+1 {
			return false
		}
		for i, c := range j.action.Checks {
			if rows[i].Scenario != j.action.Scenario || rows[i].Check != c {
				return false
			}
		}
		return rows[len(rows)-1].Scenario == j.action.Scenario && rows[len(rows)-1].Check == ""
	}
	return false
}
