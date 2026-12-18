package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// Deliberately synthetic signed transcripts test the reader's integrity logic,
// NOT real clocks, native effects, external truth or Genesis qualification.
type signedModelBackend struct {
	*campaignTestBackend
	g                    LabGuard
	agentKey, witnessKey ed25519.PrivateKey
	clock                *campaignVirtualClock
	start                time.Time
	sequence             uint64
	previous             string
	manifest             CampaignManifest
	frames               func(CampaignEvent) error
}

func (b *signedModelBackend) witness(op WitnessOperation, c campaignChunk) WitnessReceipt {
	b.sequence++
	r := WitnessReceipt{Schema: WitnessVersion, Run: b.g.RunID, Nonce: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Operation: op, Mode: b.manifest.Mode, Scope: nativeScope(b.g), Process: testDigest("external-model"), Sequence: b.sequence, ElapsedNS: int64(b.clock.at.Sub(b.start)), UTC: b.clock.at.UTC().Format(time.RFC3339Nano), Stage: "recorded", Request: testDigest("synthetic-request"), Previous: b.previous, First: c.First, Last: c.Last, Chunk: c.Hash, Tail: c.Tail, DurationNS: c.DurationNS}
	if op == WitnessStart {
		m, _ := json.Marshal(b.manifest)
		r.Chunk = hashLab(m)
	}
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.witnessKey, r.canonical()))
	b.previous = hashLab(r.canonical())
	return r
}
func (b *signedModelBackend) prepare(_ context.Context, emit func(CampaignEvent) error) error {
	_, d := fullCampaignSlots(ControllerFullRehearsal, false)
	b.manifest = CampaignManifest{Mode: ControllerFullRehearsal, Source: b.g.Source, Platform: b.g.Platform, Candidate: imageDigest(b.g.CandidateReference), Config: b.g.CandidateConfig, Scope: nativeScope(b.g), AgentPublic: b.g.Faults.AgentPublic, WitnessPublic: b.g.Faults.WitnessPublic, DurationNS: int64(d)}
	b.manifest.RequestTimeoutNS = int64(time.Second)
	if e := emit(CampaignEvent{Type: "manifest", Manifest: &b.manifest}); e != nil {
		return e
	}
	w := b.witness(WitnessChallenge, campaignChunk{})
	return emit(CampaignEvent{Type: "witness", Witness: &w})
}
func (b *signedModelBackend) attest(_ context.Context, op WitnessOperation, c campaignChunk) (WitnessReceipt, error) {
	return b.witness(op, c), nil
}
func (b *signedModelBackend) streams(_ context.Context, emit func(CampaignEvent) error) func() bool {
	b.frames = emit
	for _, id := range []string{fixtureUUID, deploymentUUID} {
		r := ControllerRow{Lane: StreamLane, Status: "stream_frames", Identity: id, Count: 1}
		if emit(CampaignEvent{Type: "sample", Sample: &r}) != nil {
			return func() bool { return false }
		}
	}
	return func() bool { return true }
}
func (b *signedModelBackend) sample(ctx context.Context, j controllerJob) []ControllerRow {
	rows := b.campaignTestBackend.sample(ctx, j)
	for i := range rows {
		rows[i].MaintenanceCapturedNS = int64(b.clock.at.Sub(b.start))
	}
	if j.lane == ProbeLane {
		rows = append(rows, ControllerRow{Lane: ProbeLane, Probe: directCanary, Status: "healthy", HTTP: 200}, ControllerRow{Lane: ProbeLane, Probe: ingressCanary, Status: "healthy", HTTP: 200})
		for i := range rows {
			rows[i].MaintenanceCapturedNS = int64(b.clock.at.Sub(b.start))
		}
	}
	if j.lane == ResourceLane {
		rows[0].Resources.CPUTimeNS = uint64(j.at)
		p := LabReceipt{Schema: LabVersion, RunID: b.g.RunID, Sequence: j.slot + 1, Action: LabResources, Request: testDigest("synthetic-resource-request"), Status: "observed", Reason: "ok", Observation: testLabObservation(b.g)}
		p.Observation.Resources = rows[0].Resources
		p.Observation.ControlProcess = rows[0].Resources.Process
		p.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.agentKey, canonicalLabReceipt(p)))
		rows[0].ResourceReceipt = &p
		for _, id := range []string{fixtureUUID, deploymentUUID} {
			if b.frames != nil {
				r := ControllerRow{Lane: StreamLane, Status: "stream_frames", Identity: id, Count: 1, MaintenanceCapturedNS: int64(b.clock.at.Sub(b.start))}
				_ = b.frames(CampaignEvent{Type: "sample", Sample: &r})
			}
		}
	}
	return rows
}
func (b *signedModelBackend) scenario(_ context.Context, a ScheduledAction, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	seed, _ := json.Marshal(struct {
		Run    string          `json:"run"`
		Action ScheduledAction `json:"action"`
	}{b.g.RunID, a})
	proof := hashLab(seed)
	caseEmit := func(e CampaignEvent) error {
		e.Scenario = a.Scenario
		if err := emit(e); err != nil {
			return err
		}
		proof = hashLab(append([]byte(proof), campaignProofPayload(e)...))
		return nil
	}
	lab := LabReceipt{Schema: LabVersion, RunID: b.g.RunID, Sequence: 1, Request: testDigest("synthetic-identity-request"), Action: LabIdentity, Status: "observed", Reason: "ok", Observation: testLabObservation(b.g)}
	lab.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.agentKey, canonicalLabReceipt(lab)))
	if a.Fault {
		for _, phase := range []Kind{Injection, Impairment, Restoration} {
			if e := caseEmit(CampaignEvent{Type: "fault", Fault: &CampaignFault{Phase: phase, Lab: &lab}}); e != nil {
				return nil, e
			}
		}
	}
	e := LiveEvent{Schema: LiveVersion, RunID: b.g.RunID, Kind: "assertion", Stage: "runtime", Verdict: Pass, Reason: "ok", Lab: &lab}
	if err := caseEmit(CampaignEvent{Type: "live", Live: &e}); err != nil {
		return nil, err
	}
	r := []CampaignCaseReceipt{}
	for _, c := range a.Checks {
		r = append(r, CampaignCaseReceipt{a.Scenario, c, Pass, proof})
	}
	return r, nil
}

func TestSyntheticSparseSignedTranscriptCannotSatisfyIntegratedRubric(t *testing.T) {
	if raceEnabled {
		t.Skip("single-goroutine transcript model; too slow under the race detector, covered by the ordinary test run")
	}
	g, agent, witness := nativeTestGuard(t)
	clock := &campaignVirtualClock{at: time.Now()}
	b := &signedModelBackend{campaignTestBackend: &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}, g: g, agentKey: agent, witnessKey: witness, clock: clock, start: clock.at}
	var data bytes.Buffer
	o := ControllerOptions{Mode: ControllerFullRehearsal, Campaign: &CampaignInputs{Guard: g}}
	result := runCampaignWorkers(context.Background(), o, b, &data, clock, func(f func()) { f() })
	if result.End != "full_rehearsal_completed" {
		t.Fatal("model collection failed", result.End)
	}
	r := VerifyCampaignEvidence(bytes.NewReader(data.Bytes()), g, ControllerFullRehearsal)
	// A valid envelope chain is not enough: this deliberately sparse model
	// has no signed socket command/replacement windows. The complete model
	// separately exercises a positive integrity-only reader result.
	if r.End != "invalid_evidence" || r.Qualification != NotQualified || len(r.MissingGates) < 2 {
		t.Fatalf("synthetic integrity result: %+v", r)
	}
	for _, edit := range []func([]byte) []byte{
		func(p []byte) []byte {
			return bytes.Replace(p, []byte(`"public_probes"`), []byte(`"private_probe"`), 1)
		},
		func(p []byte) []byte { return p[:len(p)-1] },
		func(p []byte) []byte { return bytes.Replace(p, []byte(`"checkpoint"`), []byte(`"start"`), 1) },
	} {
		bad := VerifyCampaignEvidence(bytes.NewReader(edit(append([]byte(nil), data.Bytes()...))), g, ControllerFullRehearsal)
		if bad.End != "invalid_evidence" || bad.Qualification != NotQualified {
			t.Fatal("altered signed transcript accepted")
		}
	}
	foreign := g
	f := *g.Faults
	f.WitnessPublic = g.Faults.AgentPublic
	foreign.Faults = &f
	if VerifyCampaignEvidence(bytes.NewReader(data.Bytes()), foreign, ControllerFullRehearsal).End != "invalid_evidence" {
		t.Fatal("self-declared or foreign trust accepted")
	}
}
