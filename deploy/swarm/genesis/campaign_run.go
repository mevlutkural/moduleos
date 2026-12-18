package genesis

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"regexp"
	"sync"
	"time"
)

// MaxCampaignEvidence bounds one transcript for its writer and every reader.
// On-host lane receipts make a 24h run about 271 MB, so 256 MiB ended it early.
const MaxCampaignEvidence = 512 << 20

type campaignSink struct {
	mu             sync.Mutex
	w              io.Writer
	key            Credential
	run, previous  string
	sequence       uint64
	bytes          int
	start          time.Time
	clock          campaignClock
	failed, closed bool
	active         *ScheduledAction
	faults         faultWindows
	observe        func(CampaignEvent)
	chunk          hash.Hash
	chunkFirst     uint64
	requestTimeout time.Duration
}

var evidenceAuth = regexp.MustCompile(`^[a-f0-9]{64}$`)

// authenticateEvidence appends a MAC under the private lab key to one encoded
// event. The event carries the hash of the previous line, so each MAC covers the
// whole prefix. Recovery deletes only on the word of such a transcript.
func authenticateEvidence(key Credential, data []byte) []byte {
	return append(data[:len(data)-1:len(data)-1], `,"auth":"`+evidenceMAC(key, data)+`"}`...)
}

// transcriptKey binds the MACs to the original transcript file, if it has one.
func transcriptKey(key Credential, transcript any) Credential {
	id := ""
	if f, ok := transcript.(interface{ EvidenceID() string }); ok {
		id = f.EvidenceID()
	}
	return Credential{labMAC(key.value, []byte("genesis-transcript-key-v1\n"+id))}
}

func evidenceMAC(key Credential, data []byte) string {
	return labMAC(key.value, append([]byte("genesis-transcript-v1\n"), data...))
}
func authenticEvidence(key Credential, line []byte) bool {
	n := len(line) - len(`,"auth":""}`) - 64
	if key.value == "" || n < 1 {
		return false
	}
	data := append(append([]byte{}, line[:n]...), '}')
	return hmac.Equal(line, authenticateEvidence(key, data))
}

func (s *campaignSink) emit(e CampaignEvent) error {
	_, err := s.emitAt(e)
	return err
}

// emitAt also returns the elapsed time recorded for this exact event. Another
// lane may append an event before the caller could read it back.
func (s *campaignSink) emitAt(e CampaignEvent) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.failed || s.sequence >= 500000 || !validCampaignEvent(e, s.run) {
		s.failed = true
		return 0, errors.New("campaign_evidence_invalid")
	}
	s.sequence++
	e.Schema, e.RunID, e.Sequence, e.Previous = CampaignVersion, s.run, s.sequence, s.previous
	if !s.start.IsZero() {
		e.ElapsedNS = int64(s.clock.now().Sub(s.start))
	}
	if e.Manifest != nil {
		s.requestTimeout = time.Duration(e.Manifest.RequestTimeoutNS)
	}
	if e.Type == "sample" && e.Sample != nil && (e.Sample.Status == "schedule_gap" || (e.Sample.Status == "maintenance_paused" && (s.requestTimeout <= 0 || e.ElapsedNS > e.ScheduledNS+int64(s.requestTimeout)))) {
		e.Type, e.Lane, e.Sample = "schedule_gap", MutationLane, nil
	}
	if e.Type == "fault" {
		if s.active == nil || s.active.Scenario != e.Scenario {
			s.failed = true
			return 0, errors.New("campaign_fault_invalid")
		}
		a := *s.active
		a.Fault = true
		if !s.faults.advance(a, e.Fault.Phase, time.Duration(e.ElapsedNS)) {
			s.failed = true
			return 0, errors.New("campaign_fault_invalid")
		}
	}
	e.Auth = ""
	data, err := json.Marshal(e)
	if err == nil && s.key.value != "" {
		data = authenticateEvidence(s.key, data)
	}
	if err != nil || s.bytes+len(data)+1 > MaxCampaignEvidence {
		s.failed = true
		return 0, errors.New("campaign_evidence_failed")
	}
	line := append(data, '\n')
	n, err := s.w.Write(line)
	s.bytes += n
	if err != nil || n != len(line) {
		s.failed = true
		return 0, errors.New("campaign_evidence_failed")
	}
	s.previous = hashLab(data)
	addChunk(&s.chunk, line)
	if s.observe != nil {
		s.observe(e)
	}
	return e.ElapsedNS, nil
}
func validCampaignEvent(e CampaignEvent, run string) bool {
	if e.Reason != "" && e.Type != "failed" || e.Auth != "" && !evidenceAuth.MatchString(e.Auth) {
		return false
	}
	if e.NativeCapturedNS < 0 || (e.NativeCapturedNS != 0 && (e.Type != "native" || e.Native == nil || e.Scenario != SocketLoss || (e.Native.Operation != NativeObserve && e.Native.Operation != NativeConfigure && e.Native.Operation != NativeReverse && e.Native.Operation != NativeInject))) {
		return false
	}
	if e.Dispatch != nil && e.Type != "native_dispatch" {
		return false
	}
	if e.Maintenance != nil && e.Type != "maintenance" {
		return false
	}
	if e.Probe != nil && e.Type != "probe" {
		return false
	}
	if e.Lab != nil && e.Type != "lab" {
		return false
	}
	if e.SSE != nil && e.Type != "sse" {
		return false
	}
	if e.API != nil && e.Type != "api" {
		return false
	}
	if e.Manifest != nil && e.Type != "manifest" {
		return false
	}
	if e.Native != nil && e.Type != "native" {
		return false
	}
	if e.Witness != nil && e.Type != "witness" {
		return false
	}
	if e.State != nil && e.Type != "state" {
		return false
	}
	if e.ScheduledNS < 0 || e.OriginalNS < 0 {
		return false
	}
	if e.Lane != "" && e.Type != "schedule_gap" && e.Type != "failed" {
		return false
	}
	if e.Replay != nil && e.Type != "replay" {
		return false
	}
	if e.Fault != nil && e.Type != "fault" {
		return false
	}
	if e.Scenario != "" {
		if _, ok := RequiredChecks()[e.Scenario]; !ok {
			return false
		}
	}
	switch e.Type {
	case "native_dispatch":
		return e.Scenario == SocketLoss && e.Dispatch != nil && e.Dispatch.valid() && e.Maintenance == nil && e.Sample == nil && e.Native == nil && e.Fault == nil && e.Live == nil && e.Receipt == nil && e.Replay == nil && e.Witness == nil && e.State == nil && e.Manifest == nil && e.API == nil && e.SSE == nil && e.Lab == nil && e.Probe == nil
	case "maintenance":
		p := e.Maintenance
		return p != nil && p.Ref.valid() && p.Ref.Scenario == e.Scenario && (p.Stage == "begin" || p.Stage == "end") && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Replay == nil && e.Fault == nil && e.Native == nil && e.Witness == nil && e.State == nil && e.Manifest == nil && e.API == nil && e.SSE == nil && e.Lab == nil && e.Probe == nil
	case "probe":
		return e.Probe != nil && validProbeProof(*e.Probe) && e.API == nil && e.SSE == nil && e.Lab == nil && e.Live == nil && e.Fault == nil && e.Native == nil && e.Witness == nil && e.State == nil && e.Sample == nil && e.Receipt == nil && e.Manifest == nil && e.Replay == nil
	case "lab":
		return e.Lab != nil && e.Lab.RunID == run && labActionKnown(e.Lab.Action) && e.Lab.Status == "observed" && e.Lab.Reason == "ok" && validLabObservation(e.Lab.Observation) && e.API == nil && e.SSE == nil && e.Live == nil && e.Fault == nil && e.Native == nil && e.Witness == nil && e.State == nil && e.Replay == nil && e.Sample == nil && e.Receipt == nil && e.Manifest == nil
	case "sse":
		return e.SSE != nil && validSSEProof(*e.SSE) && e.API == nil && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Native == nil && e.Witness == nil && e.Fault == nil && e.State == nil && e.Manifest == nil
	case "api":
		return e.API != nil && validAPIProof(*e.API, run) && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Native == nil && e.Witness == nil && e.Fault == nil && e.State == nil && e.Manifest == nil
	case "manifest":
		m := e.Manifest
		if m != nil && (m.RequestTimeoutNS <= 0 || m.RequestTimeoutNS > int64(10*time.Second)) {
			return false
		}
		if m == nil || e.Scenario != "" || e.Live != nil || e.Sample != nil || e.Receipt != nil || e.Fault != nil || e.Native != nil || e.Witness != nil || e.State != nil {
			return false
		}
		_, d := fullCampaignSlots(m.Mode, m.ControllerOnTarget)
		_, a := publicKey(m.AgentPublic)
		_, w := publicKey(m.WitnessPublic)
		if m.ControllerOnTarget != (m.Mode == ControllerOneHour && m.Platform == LinuxAMD64) || !sameScenarios(m.OmittedScenarios, omittedScenarios(m.ControllerOnTarget)) {
			return false
		}
		return m.Mode.Integrated() && revision.MatchString(m.Source) && (m.Platform == LinuxAMD64 || m.Platform == LinuxARM64) && digest.MatchString(m.Candidate) && digest.MatchString(m.Config) && digest.MatchString(m.Scope) && m.DurationNS == int64(d) && a && w && m.AgentPublic != m.WitnessPublic
	case "native":
		return e.Native != nil && e.Native.Run == run && e.Native.Scenario == e.Scenario && e.Native.Reason == "ok" && validNativeWire(*e.Native) && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Fault == nil
	case "witness":
		return e.Witness != nil && e.Witness.Run == run && e.Witness.Stage == "recorded" && validWitnessWire(*e.Witness) && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Fault == nil
	case "state":
		s := e.State
		return s != nil && (s.Stage == "initial" || s.Stage == "before" || s.Stage == "after") && controllerOwnedName(s.Application, run) && uuidText.MatchString(s.ID) && uuidText.MatchString(s.Project) && s.Generation >= 1 && s.Observed >= 0 && s.Observed <= s.Generation && s.Replicas >= 0 && s.Replicas <= 2 && digest.MatchString(s.Image) && digest.MatchString(s.Intent) && digest.MatchString(s.History) && (s.Runtime == nil || (s.Runtime.RunID == run && validLabObservation(s.Runtime.Observation))) && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Fault == nil
	case "schedule_gap":
		switch e.Lane {
		case ReadLane, ProbeLane, MutationLane, ResourceLane:
			return e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Scenario == ""
		case ScenarioLane:
			return e.Scenario != "" && e.Sample == nil && e.Live == nil && e.Receipt == nil
		}
		return false
	case "fault":
		if e.Fault == nil || e.Sample != nil || e.Live != nil || e.Receipt != nil || e.Replay != nil {
			return false
		}
		f := e.Fault
		if f.Native != nil {
			n := f.Native
			if f.Lab != nil || f.Replay != nil || f.Path != nil || n.Run != run || n.Scenario != e.Scenario || !validNativeWire(*n) || n.Reason != "ok" {
				return false
			}
			switch f.Phase {
			case Injection:
				return n.Injected
			case Impairment:
				return n.Impaired
			case Restoration:
				return n.Restored
			}
			return false
		}
		if f.Phase != Injection && f.Phase != Impairment && f.Phase != Restoration {
			return false
		}
		if f.Path != nil {
			if e.Scenario != ObserverPath || f.Lab != nil || f.Replay != nil || !digest.MatchString(f.Path.ControlProcess) {
				return false
			}
			switch f.Phase {
			case Injection:
				return f.Path.Stage == "path_cut"
			case Impairment:
				return f.Path.Stage == "path_unavailable" && f.Path.Unavailable && f.Path.DirectHealthy
			case Restoration:
				return f.Path.Stage == "path_recovered" && !f.Path.Unavailable && f.Path.DirectHealthy
			}
		}
		if f.Replay != nil {
			if e.Scenario != LostResponse || f.Lab != nil || f.Replay.Verdict != Pass {
				return false
			}
			if f.Phase == Injection {
				return f.Replay.Check == UpstreamAccepted && f.Replay.UpstreamHTTP == 202
			}
			return f.Replay.Check == ClientLostResponse && f.Replay.ClientEOF && f.Replay.DownstreamBytes == 0
		}
		return f.Lab != nil && f.Lab.RunID == run && f.Lab.Status == "observed" && f.Lab.Reason == "ok" && validLabObservation(f.Lab.Observation)
	case "replay":
		r := e.Replay
		if r == nil || e.Sample != nil || e.Live != nil || e.Receipt != nil || r.Schema != ReplayVersion || r.End != "completed" || r.Qualification != NotQualified || r.FixtureName != run+"-replay" || !uuidText.MatchString(r.AppID) || !uuidText.MatchString(r.DeploymentID) || r.HistoryCount != 1 || !r.Converged || len(r.Receipts) != 3 {
			return false
		}
		if r.Reason != "single_case_only" || r.Outcome != "rehearsal" || !regexp.MustCompile(`^[a-f0-9]{24}$`).MatchString(r.Correlation) {
			return false
		}
		for i, c := range RequiredChecks()[LostResponse] {
			if r.Receipts[i].Check != c || r.Receipts[i].Verdict != Pass {
				return false
			}
		}
		return r.Receipts[0].UpstreamHTTP == 202 && r.Receipts[1].ClientEOF && r.Receipts[1].DownstreamBytes == 0 && r.GenerationAfter == r.GenerationBefore+1
	case "failed":
		return validCampaignFailureReason(e) && e.Sample == nil && e.Live == nil && e.Receipt == nil
	case "fast_steady":
		return e.Scenario == "" && e.OriginalNS == 0 && e.Sample == nil && e.Live == nil && e.Receipt == nil && e.Replay == nil && e.ScheduledNS >= int64(2*fastSteady+fastSettle)
	case "prepared", "started", "scenario_started", "scenario_finished", "cleanup_started", "cleanup_finished", "finished", "invalid", "fault_intent", "recovery_verified":
		return e.Sample == nil && e.Live == nil && e.Receipt == nil
	case "sample":
		return e.Sample != nil && e.Live == nil && e.Receipt == nil && validControllerRow(*e.Sample)
	case "live":
		if e.Live == nil || e.Sample != nil || e.Receipt != nil || e.Live.RunID != run || !labRun.MatchString(run) {
			return false
		}
		r := e.Live
		if r.Kind == "intent" {
			return r.Stage == "fixture_intent" && len(r.Application) <= 63 && len(r.Application) > len(run)+1 && controllerOwnedName(r.Application, run)
		}
		if r.Kind == "created" {
			return r.Stage == "fixture_created" && r.Lab == nil && uuidText.MatchString(r.AppID) && len(r.Application) <= 63 && len(r.Application) > len(run)+1 && controllerOwnedName(r.Application, run)
		}
		return r.Kind == "assertion" && verdictValidLive(r.Verdict) && liveReason(r.Reason) && (r.AppID == "" || uuidText.MatchString(r.AppID)) && (r.DeploymentID == "" || uuidText.MatchString(r.DeploymentID)) && (r.Lab == nil || (r.Lab.RunID == run && validLabObservation(r.Lab.Observation) && labReason(r.Lab.Reason)))
	case "check":
		if e.Receipt == nil || e.Sample != nil || e.Live != nil || e.Receipt.Scenario != e.Scenario || !verdictValidLive(e.Receipt.Verdict) || !digest.MatchString(e.Receipt.Proof) {
			return false
		}
		for _, c := range RequiredChecks()[e.Scenario] {
			if c == e.Receipt.Check {
				return true
			}
		}
		// Bind checkpoints belong to H2/H20 reservations, not fabricated cases.
		return (e.Scenario == Concurrency && (e.Receipt.Check == MarkerRollout || e.Receipt.Check == MarkerRollback)) || (e.Scenario == Reboot && e.Receipt.Check == MarkerReboot)
	}
	return false
}

func validCampaignFailureReason(e CampaignEvent) bool {
	switch e.Lane {
	case "":
		if e.Scenario == LostResponse {
			return validReplayFailureReason(e.Reason)
		}
		return e.Scenario == "" && (e.Reason == "cleanup_failed" || e.Reason == "restore_uncommitted" || e.Reason == "rubric_failed" || e.Reason == "prefix_gate_failed")
	case ScenarioLane:
		if e.Scenario == "" {
			return false
		}
		switch e.Reason {
		case "scenario_error", "semantic_invalid", "cancelled", "deadline_exceeded", "fault_evidence_missing", "evidence_invalid", "check_failed", "check_invalid", "schedule_gap":
			return true
		}
		return (e.Reason != "ok" && liveReason(e.Reason)) || (e.Scenario == LostResponse && validReplayFailureReason(e.Reason))
	case ResourceLane:
		if resourceIdentityReason(e.Reason) {
			return true
		}
		fallthrough
	case ReadLane, MutationLane, ProbeLane:
		return e.Reason == "identity_mismatch" || e.Reason == "failed" || e.Reason == "evidence_invalid"
	case StreamLane:
		return e.Reason == "stream_drain_failed"
	}
	return false
}

func runCampaign(parent context.Context, o ControllerOptions, b campaignBackend, output io.Writer, clock campaignClock) (r CampaignResult) {
	return runCampaignWorkers(parent, o, b, output, clock, func(f func()) { go f() })
}
func runCampaignWorkers(parent context.Context, o ControllerOptions, b campaignBackend, output io.Writer, clock campaignClock, launch func(func())) (r CampaignResult) {
	r.CampaignReadiness = b.preflight(parent)
	r.Mode = o.Mode
	r.Schema = CampaignVersion
	r.Qualification = NotQualified
	r.Cleanup = Invalid
	r.CompletedScenarios = []ScenarioID{}
	if parent == nil || output == nil || clock == nil || (!o.Mode.Integrated()) {
		r.End = "configuration_invalid"
		return
	}
	// No output, fixture preparation, target call or campaign clock before every
	// concrete capability AND input gate is verified. No report flag bypass.
	if len(r.MissingHooks) > 0 || len(r.MissingGates) > 0 || len(r.MissingInputs) > 0 || r.End != "ready" {
		r.End = "preflight_refused"
		return
	}
	if o.Campaign == nil || !labRun.MatchString(o.Campaign.Guard.RunID) {
		r.End = "configuration_invalid"
		return
	}
	r.RunID = o.Campaign.Guard.RunID
	onTarget := o.Campaign.Guard.controllerOnTarget()
	slots, duration := fullCampaignSlots(o.Mode, onTarget)
	r.OmittedScenarios = omittedScenarios(onTarget)
	r.ScheduledDurationNS = int64(duration)
	sink := &campaignSink{w: output, key: transcriptKey(o.Campaign.LabKey, output), run: r.RunID, clock: clock, chunkFirst: 1}
	if observer, ok := b.(interface{ observe(CampaignEvent) }); ok {
		sink.observe = observer.observe
	}
	ctx, cancel := context.WithCancel(parent)
	drained := true
	defer cancel()
	emit := func(e CampaignEvent) error {
		err := sink.emit(e)
		if err != nil {
			cancel()
		}
		return err
	}
	progressWriter, publishesProgress := output.(interface{ CampaignProgress(CampaignProgress) error })
	var lastProgress CampaignProgress
	reportFailure := func(reason string) {
		if !publishesProgress || lastProgress.Failure != "" {
			return
		}
		lastProgress.Failure = reason
		_ = progressWriter.CampaignProgress(lastProgress)
	}
	recordFailure := func(e CampaignEvent, stage string) {
		if r.FailureReason == "" {
			r.FailedScenario, r.FailureStage, r.FailureReason = e.Scenario, stage, e.Reason
		}
		_ = emit(e)
		reportFailure(e.Reason)
	}
	attest := func(ctx context.Context, op WitnessOperation) error {
		a, ok := b.(campaignAttestor)
		if !ok {
			return nil
		} // test-only backends; public entry always constructs the real runtime
		var c campaignChunk
		var err error
		if op != WitnessStart {
			c, err = sink.nextChunk()
			if err != nil {
				return err
			}
		}
		if op == WitnessCollectionEnd && o.Mode.eventDriven() {
			c.DurationNS = int64(duration)
		}
		v, err := a.attest(ctx, op, c)
		if err != nil {
			return err
		}
		return emit(CampaignEvent{Type: "witness", Witness: &v})
	}
	prep, stop := context.WithTimeout(ctx, 15*time.Minute)
	err := b.prepare(prep, emit)
	stop()
	if err != nil {
		r.End = "preparation_failed"
		cancel()
	} else if emit(CampaignEvent{Type: "prepared"}) != nil {
		r.End = "output_failed"
	} else {
		if err = attest(ctx, WitnessStart); err != nil {
			r.End = "witness_start_failed"
			cancel()
		}
		sink.mu.Lock()
		sink.start = clock.now()
		sink.mu.Unlock()
		start := sink.start
		if started, ok := b.(interface{ startCampaign(time.Time) }); ok {
			started.startCampaign(start)
		}
		if ctx.Err() != nil || emit(CampaignEvent{Type: "started"}) != nil {
			r.End = "output_failed"
		} else {
			r.End = "completed"
			streamDone := b.streams(ctx, emit)
			actions := make([]ScheduledAction, len(slots))
			original := map[ScenarioID]int64{}
			for i, s := range slots {
				actions[i] = s.action
				original[s.action.Scenario] = s.originalNS
			}
			fast := o.Mode.eventDriven()
			if fast {
				actions = actions[:1]
			}
			schedule := newControllerSchedule(duration, actions)
			schedule.bursts = campaignBursts(o.Mode, 0, duration)
			// Full-run reads have independent bounded slots. A 200ms burst
			// interval must not serialize behind a merely 220ms HTTP response.
			// Other lanes, especially mutations, remain single-writer.
			schedule.readCapacity = 4
			schedule.next[ResourceLane] = 0
			type completion struct {
				finished time.Duration
				job      controllerJob
				rows     []ControllerRow
				receipts []CampaignCaseReceipt
				err      error
			}
			done := make(chan completion, 8) // four reads + four single-writer lanes
			active := 0
			bad := false
			nextCheckpoint := time.Hour
			nextProgress := time.Minute
			checkPrefix := func(elapsed time.Duration) {
				monitor, ok := b.(interface{ progress(int64) CampaignProgress })
				if !ok {
					return
				}
				p := monitor.progress(int64(elapsed))
				lastProgress = p
				if publishesProgress {
					if progressWriter.CampaignProgress(p) != nil {
						r.End = "progress_output_failed"
						bad = true
						cancel()
						return
					}
				}
				if p.Irrecoverable != "" {
					bad = true
					r.End = "prefix_gate_failed"
					recordFailure(CampaignEvent{Type: "failed", Reason: r.End}, "prefix_gate")
					r.FailureReason = p.Irrecoverable
					cancel()
				}
			}
			jobFailure := func(j controllerJob, stage, reason string) {
				id := j.action.Scenario
				if id == "" {
					sink.mu.Lock()
					if sink.active != nil {
						id = sink.active.Scenario
					}
					sink.mu.Unlock()
				}
				recordFailure(CampaignEvent{Type: "failed", Lane: j.lane, Scenario: id, Reason: reason, ScheduledNS: int64(j.at), OriginalNS: original[j.action.Scenario]}, stage)
			}
			collect := func(c completion) {
				active--
				schedule.finish(c.job)
				if bad && ctx.Err() != nil {
					return
				}
				if c.err != nil {
					bad = true
					r.End = "assertion_failed"
					stage, reason := string(c.job.lane), "scenario_error"
					var f *liveFailure
					var observation *semanticFailure
					switch {
					case errors.As(c.err, &f):
						r.RecordedFailure = r.RecordedFailure || f.verdict == Fail
						event := CampaignEvent{Lane: c.job.lane, Scenario: c.job.action.Scenario, Reason: f.reason}
						if validCampaignFailureReason(event) {
							reason = f.reason
						}
					case errors.As(c.err, &observation):
						stage, reason = observation.stage, "semantic_invalid"
					case errors.Is(c.err, context.DeadlineExceeded):
						reason = "deadline_exceeded"
					case errors.Is(c.err, context.Canceled):
						reason = "cancelled"
					}
					jobFailure(c.job, stage, reason)
					cancel()
					return
				}
				if c.job.lane == ScenarioLane {
					if c.job.action.Fault {
						sink.mu.Lock()
						witnesses := 0
						for _, f := range sink.faults.history {
							if f.action.Scenario == c.job.action.Scenario {
								witnesses++
							}
						}
						sink.mu.Unlock()
						if witnesses != 1 {
							bad = true
							r.End = "fault_evidence_missing"
							jobFailure(c.job, string(ScenarioLane), r.End)
							cancel()
							return
						}
					}
					if !campaignReceipts(c.job.action, c.receipts) {
						bad = true
						r.End = "evidence_invalid"
						jobFailure(c.job, string(ScenarioLane), r.End)
						cancel()
						return
					}
					for _, v := range c.receipts {
						v := v
						if v.Verdict != Pass {
							bad = true
							r.RecordedFailure = r.RecordedFailure || v.Verdict == Fail
						}
						_ = emit(CampaignEvent{Type: "check", Scenario: c.job.action.Scenario, ScheduledNS: int64(c.job.at), OriginalNS: original[c.job.action.Scenario], Receipt: &v})
						if v.Verdict == Fail {
							jobFailure(c.job, string(v.Check), "check_failed")
						} else if v.Verdict == Invalid {
							jobFailure(c.job, string(v.Check), "check_invalid")
						}
					}
					r.CompletedScenarios = append(r.CompletedScenarios, c.job.action.Scenario)
					if fast {
						if c.finished > c.job.at+c.job.budget || clock.now().Sub(start) > c.job.at+c.job.budget {
							bad = true
							r.End = "assertion_failed"
							jobFailure(c.job, string(ScenarioLane), "deadline_exceeded")
							cancel()
							return
						}
					}
					finishedAt, finishErr := sink.emitAt(CampaignEvent{Type: "scenario_finished", Scenario: c.job.action.Scenario, ScheduledNS: int64(c.job.at), OriginalNS: original[c.job.action.Scenario]})
					if finishErr != nil {
						finishedAt = int64(clock.now().Sub(start))
						cancel()
					}
					if fast {
						// The offline reader derives the next reservation from this event.
						if next := len(r.CompletedScenarios); next < len(slots) {
							a := slots[next].action
							a.AtNS = int64(fastNext(finishedAt))
							schedule.actions = append(schedule.actions, a)
						} else {
							var closing time.Duration
							closing, duration = closingWindow(o.Mode, finishedAt)
							r.ScheduledDurationNS = int64(duration)
							schedule.duration = duration
							schedule.bursts = campaignBursts(o.Mode, closing, duration)
							_ = emit(CampaignEvent{Type: "fast_steady", ScheduledNS: int64(duration)})
						}
					}
					sink.mu.Lock()
					sink.active = nil
					sink.mu.Unlock()
					if !bad {
						checkPrefix(clock.now().Sub(start))
					}
				} else {
					if !validCampaignJobRows(c.job, c.rows) {
						bad = true
						r.End = "evidence_invalid"
						jobFailure(c.job, string(c.job.lane), r.End)
						cancel()
						return
					}
					invalid := false
					for _, row := range c.rows {
						row := row
						row.ScheduledNS = int64(c.job.at)
						_ = emit(CampaignEvent{Type: "sample", Sample: &row, ScheduledNS: int64(c.job.at)})
						invalid = invalid || row.Status == "invalid" || row.Status == "invalid_response"
						if row.Status == "failed" || row.Status == "identity_mismatch" {
							r.RecordedFailure = true
							bad = true
							reason := row.Status
							if row.Diagnostic != "" {
								reason = row.Diagnostic
							}
							stage := string(c.job.lane)
							if row.Probe != "" {
								stage = string(row.Probe)
							}
							jobFailure(c.job, stage, reason)
							cancel()
						}
					}
					if invalid && !bad {
						checkPrefix(clock.now().Sub(start))
					}
				}
				if bad {
					cancel()
				}
			}
			for ctx.Err() == nil {
				now := clock.now()
				elapsed := now.Sub(start)
				if !controllerClockConsistent(start.UnixNano(), now.UnixNano(), elapsed) {
					r.End = "clock_invalid"
					bad = true
					cancel()
					break
				}
				if elapsed >= nextProgress {
					checkPrefix(elapsed)
					nextProgress = (elapsed/time.Minute + 1) * time.Minute
					if ctx.Err() != nil {
						break
					}
				}
				if schedule.busy[ScenarioLane] {
					a := schedule.actions[schedule.action-1]
					if elapsed > time.Duration(a.AtNS+a.BudgetNS) {
						r.End = "assertion_failed"
						bad = true
						jobFailure(controllerJob{lane: ScenarioLane, at: time.Duration(a.AtNS), action: a}, string(ScenarioLane), "deadline_exceeded")
						cancel()
						break
					}
				}
				if elapsed >= duration {
					break
				}
				if elapsed >= nextCheckpoint {
					if attest(ctx, WitnessCheckpoint) != nil {
						r.End = "checkpoint_failed"
						bad = true
						cancel()
						break
					}
					nextCheckpoint += time.Hour
				}
				jobs, gaps := schedule.advance(elapsed)
				for _, j := range gaps {
					if j.lane == ScenarioLane {
						bad = true
						jobFailure(j, string(j.lane), "schedule_gap")
					}
					_ = emit(CampaignEvent{Type: "schedule_gap", Lane: j.lane, Scenario: j.action.Scenario, ScheduledNS: int64(j.at), OriginalNS: original[j.action.Scenario]})
				}
				for _, j := range jobs {
					active++
					if j.lane == ScenarioLane {
						sink.mu.Lock()
						a := j.action
						sink.active = &a
						sink.mu.Unlock()
						_ = emit(CampaignEvent{Type: "scenario_started", Scenario: j.action.Scenario, ScheduledNS: int64(j.at), OriginalNS: original[j.action.Scenario]})
					}
					job := j
					launch(func() {
						j := job
						c := completion{job: j}
						jobCtx := ctx
						stop := func() {}
						if j.lane == ReadLane || j.lane == MutationLane {
							if j.lane == MutationLane {
								jobCtx = context.WithValue(jobCtx, mutationSlotKey{}, start.Add(j.at))
							}
							jobCtx, stop = context.WithDeadline(jobCtx, start.Add(j.at).Add(o.RequestTimeout))
							defer stop()
						}
						if j.lane == ScenarioLane {
							remaining := start.Add(j.at + j.budget).Sub(clock.now())
							jobCtx, stop = context.WithTimeout(ctx, max(0, remaining))
							defer stop()
							c.receipts, c.err = b.scenario(jobCtx, j.action, emit)
						} else {
							c.rows = b.sample(jobCtx, j)
						}
						c.finished = clock.now().Sub(start)
						done <- c
					})
				}
				// Collect already-completed work before advancing a deadline. This
				// also makes virtual-time tests deterministic with inline workers.
				select {
				case c := <-done:
					collect(c)
					continue
				default:
				}
				wake, stopWait := clock.wait(max(0, start.Add(schedule.wake()).Sub(clock.now())))
				select {
				case c := <-done:
					collect(c)
				case <-ctx.Done():
				case <-wake:
				}
				stopWait()
			}
			// At the immutable end, never manufacture catch-up observations.
			pending, gaps := schedule.advance(min(duration, clock.now().Sub(start)))
			gaps = append(gaps, pending...)
			if len(gaps) > 0 {
				for _, j := range gaps {
					if j.lane == ScenarioLane {
						bad = true
						jobFailure(j, string(j.lane), "schedule_gap")
					}
					_ = emit(CampaignEvent{Type: "schedule_gap", Lane: j.lane, Scenario: j.action.Scenario, ScheduledNS: int64(j.at), OriginalNS: original[j.action.Scenario]})
				}
			}
			if !bad && ctx.Err() == nil {
				if attest(ctx, WitnessCollectionEnd) != nil {
					r.End = "witness_duration_failed"
					bad = true
				}
			}
			cancel()
			budget := 5 * time.Second
			if schedule.busy[ScenarioLane] {
				// A fault reverses itself first, see campaignNativeCase.abort.
				// Cleanup is only possible after that.
				budget = 100 * time.Second
			}
			drain := time.NewTimer(budget)
			for active > 0 {
				select {
				case c := <-done:
					collect(c)
				case <-drain.C:
					r.End = "drain_failed"
					bad = true
					drained = false
					active = 0
				}
			}
			drain.Stop()
			if !streamDone() {
				bad = true
				r.End = "stream_drain_failed"
				recordFailure(CampaignEvent{Type: "failed", Lane: StreamLane, Reason: r.End}, string(StreamLane))
			}
			if parent.Err() != nil {
				bad = true
				r.End = "cancelled"
			}
			sink.mu.Lock()
			openFault := sink.faults.active != nil
			sink.mu.Unlock()
			if openFault {
				bad = true
				r.End = "fault_not_restored"
			}
			if len(r.CompletedScenarios) != len(slots) {
				bad = true
				if r.End == "completed" {
					r.End = "incomplete_schedule"
				}
			}
			if !bad {
				// The last scale keeps its full 120 seconds to converge.
				evaluate, stop := context.WithTimeout(parent, 3*time.Minute)
				err = b.evaluate(evaluate)
				stop()
				if err != nil {
					bad = true
					r.End = "rubric_failed"
					recordFailure(CampaignEvent{Type: "failed", Reason: r.End}, "rubric")
					if r.FailureStage == "rubric" {
						r.FailureReason = err.Error()
					}
				}
				if parent.Err() != nil {
					bad = true
					r.End = "cancelled"
				}
			}
			if bad && r.End == "completed" {
				r.End = "observations_failed"
			}
			if r.RecordedFailure {
				r.End = "assertion_failed"
			}
		}
	}
	if !sink.start.IsZero() {
		r.ElapsedNS = int64(clock.now().Sub(sink.start))
	}
	if r.End != "completed" {
		reportFailure(r.End)
	}
	if !drained {
		// Unknown in-flight effects: never start a second cleanup writer.
		sink.mu.Lock()
		sink.closed = true
		r.Events = sink.sequence
		sink.mu.Unlock()
		r.Cleanup = Invalid
		return
	}
	// Cleanup runs on its own bounded context after cancellation and before any
	// final result. It never rewrites a scenario failure into success.
	_ = emit(CampaignEvent{Type: "cleanup_started"})
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	err = b.cleanup(cleanup, emit)
	stop()
	r.Cleanup = Pass
	if err != nil {
		r.Cleanup = Fail
		r.RecordedFailure = true
		reason := "cleanup_failed"
		var failure *liveFailure
		if errors.As(err, &failure) && failure.reason == "restore_uncommitted" {
			reason = failure.reason
		}
		recordFailure(CampaignEvent{Type: "failed", Reason: reason}, "cleanup")
		if r.End == "completed" {
			r.End = "cleanup_failed"
		}
	} else {
		_ = emit(CampaignEvent{Type: "cleanup_finished"})
	}
	if r.End == "completed" {
		_ = emit(CampaignEvent{Type: "finished"})
		finish, stop := context.WithTimeout(context.Background(), 30*time.Second)
		if attest(finish, WitnessFinish) != nil {
			r.End = "witness_finish_failed"
		}
		stop()
	}
	if r.End == "completed" {
		if o.Mode == ControllerOneHour {
			r.End = "one_hour_completed"
		} else if o.Mode == ControllerFastRehearsal {
			r.End = "fast_rehearsal_completed"
		} else if o.Mode == ControllerFullRehearsal {
			r.End = "full_rehearsal_completed"
		} else {
			r.End = "campaign_evidence_collected"
		}
	}
	// A complete collection cannot qualify without the independent verifier.
	sink.mu.Lock()
	sink.closed = true
	r.Events = sink.sequence
	if sink.failed {
		r.End = "output_failed"
	}
	sink.mu.Unlock()
	return
}

func campaignReceipts(a ScheduledAction, r []CampaignCaseReceipt) bool {
	if len(r) != len(a.Checks) {
		return false
	}
	for i, v := range r {
		if v.Scenario != a.Scenario || v.Check != a.Checks[i] || !verdictValidLive(v.Verdict) || !digest.MatchString(v.Proof) {
			return false
		}
	}
	return true
}
