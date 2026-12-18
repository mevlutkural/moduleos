package genesis

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sort"
	"time"
)

// This reader verifies the integrated transcript, its signatures and the
// independent witness's duration/checkpoint chain. It deliberately does not
// promote these checks into release qualification: artifact attestations and
// complete, independently interpreted scenario oracles remain separate gates.
type CampaignEvidenceResult struct {
	PrefixCleanupSequence uint64           `json:"scenario_cleanup_rejected_sequence,omitempty"`
	RejectedSequence      uint64           `json:"rejected_sequence,omitempty"`
	RejectedEvent         string           `json:"rejected_event,omitempty"`
	Rule                  string           `json:"rule,omitempty"`
	CleanupMissing        []CleanupDeficit `json:"cleanup_missing,omitempty"`
	Configuration         string           `json:"configuration,omitempty"`
	CandidateSubject      string           `json:"candidate_subject,omitempty"`
	Schema                string           `json:"schema"`
	Qualification         Outcome          `json:"qualification"`
	End                   string           `json:"end"`
	Events                uint64           `json:"events"`
	SignedReceipts        uint64           `json:"signed_receipts"`
	Checkpoints           int              `json:"checkpoints"`
	MissingGates          []string         `json:"missing_gates"`
	OmittedScenarios      []ScenarioID     `json:"omitted_scenarios,omitempty"` // not executed, not passed
}

func campaignProofPayload(e CampaignEvent) []byte {
	b, _ := json.Marshal(struct {
		Type             string               `json:"type"`
		Scenario         ScenarioID           `json:"scenario"`
		Live             *LiveEvent           `json:"live,omitempty"`
		Fault            *CampaignFault       `json:"fault,omitempty"`
		Replay           *ReplayResult        `json:"replay,omitempty"`
		Native           *NativeReceipt       `json:"native,omitempty"`
		Witness          *WitnessReceipt      `json:"witness,omitempty"`
		State            *StateReceipt        `json:"state,omitempty"`
		API              *APIProof            `json:"api,omitempty"`
		SSE              *SSEProof            `json:"sse,omitempty"`
		Lab              *LabReceipt          `json:"lab,omitempty"`
		Probe            *ProbeProof          `json:"probe,omitempty"`
		Maintenance      *CampaignMaintenance `json:"maintenance,omitempty"`
		Dispatch         *NativeDispatch      `json:"dispatch,omitempty"`
		NativeCapturedNS int64                `json:"native_captured_ns,omitempty"`
	}{e.Type, e.Scenario, e.Live, e.Fault, e.Replay, e.Native, e.Witness, e.State, e.API, e.SSE, e.Lab, e.Probe, e.Maintenance, e.Dispatch, e.NativeCapturedNS})
	return b
}

type evidenceChunkLine struct {
	sequence uint64
	raw      []byte
	tail     string
}
type evidenceTailReader struct {
	r    io.Reader
	last byte
	n    int64
}

func (r *evidenceTailReader) Read(p []byte) (int, error) {
	n, e := r.r.Read(p)
	if n > 0 {
		r.last = p[n-1]
		r.n += int64(n)
	}
	return n, e
}

func VerifyCampaignEvidence(input io.Reader, g LabGuard, mode ControllerMode) (r CampaignEvidenceResult) {
	return verifyCampaignEvidence(input, g, mode, "", "")
}

// VerifyCompleteCampaignEvidence additionally verifies the signed exact
// candidate, actual collector fingerprints and independently interpreted case
// observations. A successful campaign is not publication/release authorization.
func VerifyCompleteCampaignEvidence(input io.Reader, g LabGuard, mode ControllerMode, bundle, trust string) CampaignEvidenceResult {
	if bundle == "" || trust == "" {
		return CampaignEvidenceResult{Schema: CampaignVersion, Qualification: NotQualified, End: "invalid_evidence", MissingGates: []string{"candidate_proof"}}
	}
	return verifyCampaignEvidence(input, g, mode, bundle, trust)
}
func verifyCampaignEvidence(input io.Reader, g LabGuard, mode ControllerMode, bundle, trust string) (r CampaignEvidenceResult) {
	return verifyCampaignEvidenceWithPrefix(input, g, mode, bundle, trust, false)
}
func verifyCampaignEvidenceWithPrefix(input io.Reader, g LabGuard, mode ControllerMode, bundle, trust string, prefix bool) (r CampaignEvidenceResult) {
	r = CampaignEvidenceResult{Schema: CampaignVersion, Qualification: NotQualified, End: "invalid_evidence", MissingGates: []string{"signed_candidate_and_native_attestations", "independent_complete_scenario_oracles", "release_acceptance"}}
	if input == nil || !g.validate() || g.Faults == nil || !mode.Integrated() || !placementAllowed(mode, g) {
		return
	}
	onTarget := g.controllerOnTarget()
	r.OmittedScenarios = omittedScenarios(onTarget)
	limited := &io.LimitedReader{R: input, N: MaxCampaignEvidence + 1}
	tailReader := &evidenceTailReader{r: limited}
	scan := bufio.NewScanner(tailReader)
	scan.Buffer(make([]byte, 4096), 65536)
	if prefix {
		scan.Split(campaignPrefixLine)
	}
	m := newCampaignMetrics(mode, onTarget)
	m.canaries = true
	slots, duration := fullCampaignSlots(mode, onTarget)
	var previous string
	var elapsed int64
	manifestSeen, started, collection, cleanup, finished := false, false, false, false, false
	cleanupNative := false
	cleanupObserved := cleanupFacts{}
	var manifestHash string
	var manifest CampaignManifest
	var candidate *VerifiedCandidate
	var prefixCleanup scenarioCleanup
	witnessFinished := false
	var observations []CampaignEvent
	collectors := map[string]bool{}
	configurations := map[string]bool{}
	var active *ScheduledAction
	fast := mode.eventDriven()
	fastAt := mode.steadyWindow()
	var lastCaseEnd int64
	fastEnd := false
	var proof string
	checks := map[CheckID]bool{}
	nextCase := 0
	witnesses := map[uint64]WitnessReceipt{}
	witnessEvents := map[uint64]uint64{}
	var pending []evidenceChunkLine
	pendingBytes := 0
	chunkFirst := uint64(1)
	labSignature := func(p *LabReceipt) bool {
		if p == nil {
			return true
		}
		if bundle != "" {
			collectors["agent:"+p.Collector] = true
			configurations[p.Observation.Configuration] = true
		}
		o := p.Observation
		if p.Schema != LabVersion || p.Sequence == 0 || p.Sequence > 200000 || !digest.MatchString(p.Request) || p.ElapsedNS < 0 || p.ElapsedNS > int64(labActionBudget(p.Action)+5*time.Second) || !labActionKnown(p.Action) || o.Platform != g.Platform || o.Engine != hashLab([]byte(g.EngineID)) || o.Source != g.Source || o.ControlImage != g.CandidateConfig || o.CandidateManifest != imageDigest(g.CandidateReference) || o.ControlProcess == "" || o.Boot == "" || o.SSEGlobal != g.SSEGlobal || o.SSEPerApp != g.SSEPerApp || p.RunID != g.RunID || p.Status != "observed" || p.Reason != "ok" || !validLabObservation(p.Observation) || !verifyLabSignature(*p, g.Faults.AgentPublic) {
			return false
		}
		r.SignedReceipts++
		cleanupObserved.lab(p, g.RunID)
		return true
	}
	nativeSignature := func(p *NativeReceipt) bool {
		if p == nil {
			return true
		}
		if bundle != "" {
			collectors["agent:"+p.Collector] = true
			if p.Observation != nil {
				configurations[p.Observation.Configuration] = true
			}
		}
		if !p.verify(g.Faults.AgentPublic) || p.Run != g.RunID || p.Scope != nativeScope(g) || p.Reason != "ok" {
			return false
		}
		r.SignedReceipts++
		return true
	}
	for scan.Scan() {
		r.RejectedSequence = r.Events + 1
		r.RejectedEvent, r.Rule = "", "invalid_event_envelope"
		line := scan.Bytes()
		var e CampaignEvent
		if decodeLab(line, &e) != nil || !validCampaignEvent(e, g.RunID) || e.Schema != CampaignVersion || e.RunID != g.RunID || e.Sequence != r.Events+1 || e.Sequence > 500000 || e.Previous != previous || e.ElapsedNS < elapsed || e.ElapsedNS < 0 || e.ElapsedNS > int64(27*time.Hour) {
			return
		}
		canonical, _ := json.Marshal(e)
		if !bytes.Equal(line, canonical) {
			r.Rule = "noncanonical_event"
			return
		}
		r.RejectedEvent, r.Rule = e.Type, "invalid_"+e.Type
		if finished && e.Type != "witness" {
			return
		}
		if e.Live != nil && !labSignature(e.Live.Lab) {
			return
		}
		if e.Fault != nil && (!labSignature(e.Fault.Lab) || !nativeSignature(e.Fault.Native)) {
			return
		}
		if e.State != nil && !labSignature(e.State.Runtime) {
			return
		}
		collector := ""
		if candidate != nil {
			collector = candidate.Agent
		}
		if !verifyHostLaneSample(e, g, manifest.OnHostLanes, collector) {
			r.Rule = "invalid_on_host_lane_receipt"
			return
		}
		if e.Sample != nil && e.Sample.HostTiming != nil {
			r.SignedReceipts++
		}
		if e.API != nil {
			cleanupObserved.api(e.API)
		}
		cleanupObserved.live(e.Live, g.RunID)
		if e.Sample != nil && e.Sample.Resources != nil {
			p := e.Sample.ResourceReceipt
			if p == nil || p.Action != LabResources || !labSignature(p) || p.Observation.Resources == nil || p.Observation.Resources.Process != p.Observation.ControlProcess || p.Observation.Resources.Boot != p.Observation.Boot {
				return
			}
			a, _ := json.Marshal(p.Observation.Resources)
			b, _ := json.Marshal(e.Sample.Resources)
			if !bytes.Equal(a, b) {
				return
			}
		}
		if !nativeSignature(e.Native) {
			return
		}
		if n := e.Native; n != nil && n.Operation == NativeFinalize {
			if !collection || cleanup || cleanupNative || n.Scenario != "" || n.Stage != "ready" || !n.Restored || n.Observation == nil || !digest.MatchString(n.Volume) {
				return
			}
			o := n.Observation
			if o.Platform != g.Platform || o.Source != g.Source || o.ControlImage != g.CandidateConfig || o.CandidateManifest != imageDigest(g.CandidateReference) || o.Engine != hashLab([]byte(g.EngineID)) {
				return
			}
			cleanupNative = true
		}
		if !labSignature(e.Lab) {
			return
		}
		if e.Witness != nil {
			v := *e.Witness
			if bundle != "" {
				collectors["witness:"+v.Collector] = true
			}
			if !v.verify(g.Faults.WitnessPublic) || v.Scope != nativeScope(g) || v.Run != g.RunID || v.Mode != mode || v.Stage != "recorded" {
				r.Rule = "witness_signature_or_scope"
				return
			}
			if _, ok := witnesses[v.Sequence]; ok {
				return
			}
			witnesses[v.Sequence] = v
			witnessEvents[v.Sequence] = e.Sequence
			r.SignedReceipts++
			if v.Operation == WitnessAbort {
				return
			}
			if v.Arm != nil {
				at, err := time.Parse(time.RFC3339Nano, v.UTC)
				if err != nil || !v.Arm.valid(g, e.Scenario, v.Arm.Lease, at) {
					return
				}
			}
			if v.Operation == WitnessStart && (!manifestSeen || v.Chunk != manifestHash || started) {
				return
			}
			if v.Operation == WitnessStart && bundle != "" {
				at, e := time.Parse(time.RFC3339Nano, v.UTC)
				if e != nil {
					return
				}
				c, e := VerifyCandidateBundle(bundle, trust, g, manifest.Build, at)
				if e != nil || c.Digest != manifest.Proof || manifest.Rubric != semanticRubric {
					r.Rule = "candidate_proof_at_witness_start"
					return
				}
				candidate = &c
			}
			if v.Operation == WitnessCheckpoint || v.Operation == WitnessCollectionEnd || v.Operation == WitnessFinish {
				if v.First != chunkFirst || len(pending) == 0 || v.Last >= e.Sequence {
					return
				}
				if v.Operation == WitnessFinish && v.Last != e.Sequence-1 {
					return
				}
				h := sha256.New()
				consumed := 0
				tail := ""
				for _, p := range pending {
					if p.sequence > v.Last {
						break
					}
					_, _ = h.Write(p.raw)
					tail = p.tail
					consumed++
					pendingBytes -= len(p.raw)
				}
				if consumed == 0 || pending[consumed-1].sequence != v.Last || v.Tail != tail || v.Chunk != "sha256:"+hex.EncodeToString(h.Sum(nil)) {
					return
				}
				pending = append([]evidenceChunkLine(nil), pending[consumed:]...)
				chunkFirst = v.Last + 1
				if v.Operation == WitnessCheckpoint {
					r.Checkpoints++
				}
				if v.Operation == WitnessCollectionEnd {
					if fast && (!fastEnd || v.DurationNS != int64(duration)) || collection || nextCase != len(slots) || active != nil || v.ElapsedNS < int64(duration) || v.ElapsedNS > int64(duration+30*time.Second) {
						return
					}
					collection = true
				}
				if v.Operation == WitnessFinish {
					if !collection || !cleanup || !finished {
						return
					}
					witnessFinished = true
				}
			}
		}
		switch e.Type {
		case "manifest":
			if manifestSeen || started || e.Manifest.Mode != mode || e.Manifest.ControllerOnTarget != onTarget || e.Manifest.Scope != nativeScope(g) || e.Manifest.Source != g.Source || e.Manifest.Platform != g.Platform || e.Manifest.Config != g.CandidateConfig || e.Manifest.Candidate != imageDigest(g.CandidateReference) || e.Manifest.AgentPublic != g.Faults.AgentPublic || e.Manifest.WitnessPublic != g.Faults.WitnessPublic {
				return
			}
			manifestSeen = true
			manifest = *e.Manifest
			b, _ := json.Marshal(e.Manifest)
			manifestHash = hashLab(b)
		case "started":
			if started || !manifestSeen {
				return
			}
			started = true
		case "scenario_started":
			if fast && nextCase < len(slots) {
				slots[nextCase].action.AtNS = int64(fastAt)
				if e.ElapsedNS < int64(fastAt) || e.ElapsedNS >= int64(fastAt)+slots[nextCase].action.BudgetNS {
					return
				}
			}
			if !started || active != nil || nextCase >= len(slots) || e.Scenario != slots[nextCase].action.Scenario || e.ScheduledNS != slots[nextCase].action.AtNS || e.OriginalNS != slots[nextCase].originalNS {
				return
			}
			a := slots[nextCase].action
			active = &a
			checks = map[CheckID]bool{}
			seed, _ := json.Marshal(struct {
				Run    string          `json:"run"`
				Action ScheduledAction `json:"action"`
			}{g.RunID, a})
			proof = hashLab(seed)
			observations = nil
		case "check":
			if active == nil || e.Scenario != active.Scenario || e.Receipt.Proof != proof || e.Receipt.Verdict != Pass || checks[e.Receipt.Check] {
				return
			}
			checks[e.Receipt.Check] = true
		case "scenario_finished":
			if active == nil || e.Scenario != active.Scenario || len(checks) != len(active.Checks) {
				return
			}
			for _, c := range active.Checks {
				if !checks[c] {
					return
				}
			}
			if bundle != "" {
				if candidate == nil {
					return
				}
				if err := verifyCaseSemantics(g, active.Scenario, observations, candidate.Agent, candidate.Witness, manifest.Build); err != nil {
					r.MissingGates = []string{err.Error()}
					r.Rule = err.Error()
					return
				}
			}
			if fast {
				if e.ScheduledNS != active.AtNS || e.OriginalNS != slots[nextCase].originalNS || e.ElapsedNS < active.AtNS || e.ElapsedNS > active.AtNS+active.BudgetNS {
					return
				}
				fastAt, lastCaseEnd = fastNext(e.ElapsedNS), e.ElapsedNS
			}
			active = nil
			nextCase++
		case "fast_steady":
			_, closingEnd := closingWindow(mode, lastCaseEnd)
			if !fast || fastEnd || !started || active != nil || nextCase != len(slots) || e.ScheduledNS != int64(closingEnd) || e.ElapsedNS > int64(fastAt) || time.Duration(e.ScheduledNS) > duration {
				return
			}
			duration, fastEnd = time.Duration(e.ScheduledNS), true
		case "cleanup_finished":
			if prefix || bundle != "" {
				r.CleanupMissing = cleanupObserved.deficits(cleanupNative)
			}
			if !collection || cleanup || bundle != "" && (!cleanupNative || !cleanupObserved.complete()) {
				if collection && !cleanup && bundle != "" {
					r.Rule = "cleanup_facts_incomplete"
				}
				return
			}
			cleanup = true
		case "finished":
			if !cleanup || finished {
				return
			}
			finished = true
		case "invalid", "failed":
			if e.Type == "failed" {
				r.Rule = e.Reason
			}
			return
		default:
			if e.Scenario != "" {
				if active == nil || e.Scenario != active.Scenario {
					return
				}
				proof = hashLab(append([]byte(proof), campaignProofPayload(e)...))
				if bundle != "" {
					if len(observations) >= 4096 {
						return
					}
					observations = append(observations, e)
				}
			}
		}
		m.observe(e)
		if prefix {
			prefixCleanup.observe(e, g.RunID)
			r.PrefixCleanupSequence = prefixCleanup.firstViolation
		}
		previous = hashLab(line)
		elapsed = e.ElapsedNS
		r.Events = e.Sequence
		raw := append(append([]byte(nil), line...), '\n')
		pending = append(pending, evidenceChunkLine{e.Sequence, raw, previous})
		pendingBytes += len(raw)
		if pendingBytes > 32<<20 {
			return
		}
	}
	r.RejectedSequence, r.RejectedEvent = 0, ""
	r.Rule = "campaign_evidence_incomplete"
	if scan.Err() != nil || limited.N <= 0 || !prefix && (tailReader.n == 0 || tailReader.last != '\n') {
		r.Rule = "invalid_evidence_framing"
		r.RejectedSequence = r.Events + 1
		return
	}
	if !finished || !collection || !cleanup || len(witnesses) == 0 || prefix && (!witnessFinished || tailReader.last != '\n') {
		if prefix {
			r.End = "incomplete_evidence"
		}
		return
	}
	if err := m.evaluate(); err != nil {
		r.Rule = err.Error()
		return
	}
	if err := m.scalesObserved(); err != nil {
		r.Rule = err.Error()
		return
	}
	r.Rule = "invalid_witness_chain"
	ordered := make([]WitnessReceipt, 0, len(witnesses))
	for _, v := range witnesses {
		ordered = append(ordered, v)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Sequence < ordered[j].Sequence })
	var chain, process string
	var last int64
	startedWitness, endedWitness := false, false
	var hour int64 = 1
	for i, v := range ordered {
		r.RejectedSequence, r.RejectedEvent = witnessEvents[v.Sequence], "witness"
		if i == 0 {
			if v.Operation != WitnessChallenge || v.ElapsedNS != 0 {
				return
			}
			process = v.Process
			chain = v.Previous
		}
		if (i > 0 && v.Sequence != ordered[i-1].Sequence+1) || v.Previous != chain || v.Process != process || v.ElapsedNS < last {
			return
		}
		switch v.Operation {
		case WitnessStart:
			if startedWitness {
				return
			}
			startedWitness = true
		case WitnessCheckpoint:
			if !startedWitness || endedWitness || v.ElapsedNS < hour*int64(time.Hour) || v.ElapsedNS > hour*int64(time.Hour)+int64(30*time.Second) {
				return
			}
			hour++
		case WitnessCollectionEnd:
			if !startedWitness || endedWitness {
				return
			}
			endedWitness = true
		case WitnessFinish:
			if i != len(ordered)-1 || !endedWitness {
				return
			}
		}
		last = v.ElapsedNS
		chain = hashLab(v.canonical())
	}
	if ordered[len(ordered)-1].Operation != WitnessFinish || r.Checkpoints != int((duration-time.Nanosecond)/time.Hour) {
		return
	}
	r.End = "transcript_integrity_verified_not_qualified"
	r.Rule = ""
	r.RejectedSequence, r.RejectedEvent = 0, ""
	if bundle != "" {
		if candidate == nil {
			return CampaignEvidenceResult{Schema: CampaignVersion, Qualification: NotQualified, End: "invalid_evidence"}
		}
		subject, _ := json.Marshal(candidate.Subject)
		r.CandidateSubject = hashLab(subject)
		r.Configuration = candidate.Configuration
		for key := range collectors {
			if key != "agent:"+candidate.Agent && key != "witness:"+candidate.Witness {
				return CampaignEvidenceResult{Schema: CampaignVersion, Qualification: NotQualified, End: "invalid_evidence"}
			}
		}
		if len(configurations) != 1 || !configurations[candidate.Configuration] {
			return CampaignEvidenceResult{Schema: CampaignVersion, Qualification: NotQualified, End: "invalid_evidence", MissingGates: []string{"frozen_configuration"}}
		}
		r.MissingGates = []string{"security_recheck_before_release_approval", "maintainer_release_approval", "release_publication_and_anonymous_exact_artifact_smoke"}
		r.End = "full_rehearsal_verified_not_qualified"
		if fast {
			r.End = "fast_rehearsal_verified_not_qualified"
		}
		if mode == ControllerOneHour {
			r.End = "one_hour_verified_not_release_approval"
			r.Qualification = oneHourPass
		}
		if mode == ControllerCampaign {
			r.End = "campaign_verified_not_release_approval"
			r.Qualification = Outcome("campaign_pass")
		}
	}
	return
}
