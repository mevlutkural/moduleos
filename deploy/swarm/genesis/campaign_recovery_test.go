package genesis

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recoveryFixture lets a controller create its fixtures and then abandon them,
// as a killed process would: no cleanup, only the durable transcript remains.
func recoveryFixture(t *testing.T) (RecoveryOptions, *liveModel, []byte, *LabClient) {
	t.Helper()
	o, m := liveModelOptions(t, "")
	var transcript bytes.Buffer
	sink := &campaignSink{w: &transcript, run: o.Guard.RunID, clock: realCampaignClock{}, chunkFirst: 1}
	b := newCampaignRuntime(ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}})
	t.Cleanup(b.close)
	if err := b.prepare(context.Background(), sink.emit); err != nil {
		t.Fatal(err)
	}
	b.live.output = campaignLiveWriter{sink.emit, o.Guard.RunID, nil}
	if err := b.live.runtimeCase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(m.apps) < 13 || len(m.projects) != 4 || !m.markerPrepared {
		t.Fatal("fixture did not leave resources", len(m.apps), len(m.projects))
	}
	return RecoveryOptions{Guard: o.Guard, Expected: o.Expected, APIBase: o.APIBase, LabBase: o.LabBase, APIKey: o.APIKey, RotateKey: Credential{strings.Repeat("z", 64)}, LabKey: o.LabKey}, m, transcript.Bytes(), b.lab
}

func runRecovery(t *testing.T, o RecoveryOptions, evidence []byte, reversed func(ScenarioID, string) bool) RecoveryResult {
	t.Helper()
	ledger, err := readRecoveryLedger(bytes.NewReader(evidence), o.Guard)
	if err != nil {
		t.Fatal(err)
	}
	lab, err := NewLabClient(o.LabBase, o.Guard.RunID, o.LabKey)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	lab.readContinuity = true
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	r := RecoveryResult{Unresolved: []string{}}
	recoverOwned(ctx, o, ledger, lab, reversed, &r)
	return r
}

func TestRecoveryRemovesOnlyRecordedFixturesAfterControllerDeath(t *testing.T) {
	o, m, evidence, dead := recoveryFixture(t)
	m.mu.Lock()
	m.apps["production"] = replayApp{ID: fixtureUUID, Name: "production", DesiredGeneration: 1}
	unrecorded := o.Guard.RunID + "-unrecorded"
	m.apps[unrecorded] = replayApp{ID: fixtureUUID, Name: unrecorded, DesiredGeneration: 1}
	m.projects["production"] = fixtureUUID
	m.mu.Unlock()
	// A crash can tear the last line; the durable prefix still proves ownership.
	evidence = append(append([]byte{}, evidence...), []byte(`{"schema":"gen`)...)
	// The run died after key rotation: its first key is already rejected.
	o.APIKey, o.RotateKey = o.RotateKey, o.APIKey
	r := runRecovery(t, o, evidence, nil)
	if r.End != "recovered" || r.Projects != 4 || r.Applications < 13 || m.markerPrepared {
		t.Fatalf("incomplete recovery: %+v", r)
	}
	if len(m.apps) != 2 || len(m.projects) != 1 || m.apps["production"].ID == "" || m.projects["production"] == "" {
		t.Fatal("unowned resources changed", len(m.apps), len(m.projects))
	}
	// A controller that was still alive must not continue beside recovery.
	if receipt, err := dead.Do(context.Background(), LabRequest{Action: LabIdentity}); err == nil || receipt.Reason != "lease_conflict" {
		t.Fatal("previous controller kept its lease")
	}
	if r = runRecovery(t, o, evidence, nil); r.End != "recovered" {
		t.Fatalf("recovery is not repeatable: %+v", r)
	}
}

func TestRecoveryRefusesForeignIncarnationAndOpenFault(t *testing.T) {
	o, m, evidence, _ := recoveryFixture(t)
	ledger, err := readRecoveryLedger(bytes.NewReader(evidence), o.Guard)
	if err != nil {
		t.Fatal(err)
	}
	marker := o.Guard.RunID + "-marker"
	if len(ledger.apps[marker].ids) == 0 {
		t.Fatal("recorded identity lost")
	}
	m.mu.Lock()
	a := m.apps[marker]
	a.ID = "70000000-0000-4000-8000-000000000001"
	m.apps[marker] = a
	m.mu.Unlock()
	if r := runRecovery(t, o, evidence, nil); r.End != "incomplete" || m.apps[marker].ID != a.ID {
		t.Fatal("foreign incarnation removed", r)
	}

	o, m, evidence, _ = recoveryFixture(t)
	if ledger, err = readRecoveryLedger(bytes.NewReader(evidence), o.Guard); err != nil {
		t.Fatal(err)
	}
	ledger.leases[DiskPressure] = testDigest("lease")
	before := len(m.apps)
	lab, _ := NewLabClient(o.LabBase, o.Guard.RunID, o.LabKey)
	defer lab.Close()
	r := RecoveryResult{}
	recoverOwned(context.Background(), o, ledger, lab, func(ScenarioID, string) bool { return false }, &r)
	if r.End != "incomplete" || len(r.Unresolved) != 1 || r.Unresolved[0] != "fault:"+string(DiskPressure) || len(m.apps) != before {
		t.Fatal("deleted through an open fault", r)
	}
}

func TestRecoveryLedgerRefusesEditedTranscript(t *testing.T) {
	o, _, evidence, _ := recoveryFixture(t)
	lines := bytes.SplitAfter(evidence, []byte("\n"))
	for name, data := range map[string][]byte{
		"empty":   nil,
		"missing": bytes.Join(append(append([][]byte{}, lines[:2]...), lines[3:]...), nil),
		"renamed": bytes.Replace(evidence, []byte("-marker"), []byte("-parker"), 1),
	} {
		if _, err := readRecoveryLedger(bytes.NewReader(data), o.Guard); err == nil {
			t.Fatal("accepted", name)
		}
	}
	other := o.Guard
	other.RunID = "genesis-bbbbbbbbbbbbbbbb"
	if _, err := readRecoveryLedger(bytes.NewReader(evidence), other); err == nil {
		t.Fatal("another run's transcript accepted")
	}
}

func TestRecoveryLeasePermitsOnlyCleanup(t *testing.T) {
	g := testLabGuard(t)
	j, err := openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	request := func(session string, sequence uint64, action LabAction) string {
		r := LabRequest{Schema: LabVersion, RunID: g.RunID, Session: strings.Repeat(session, 32), Sequence: sequence, Action: action}
		switch action {
		case LabMarkerCleanup:
			r.Application, r.AppID, r.Generation, r.Replicas, r.Image = g.RunID+"-marker", fixtureUUID, 1, 1, "a"
		case LabForeignCreate:
			r.Application = g.RunID + "-foreign"
		}
		return j.begin(r, testDigest("request"))
	}
	// The controller died with a mutation pending.
	if request("a", 1, LabPrepareMarker) != "ok" {
		t.Fatal("original lease refused")
	}
	if request("b", 1, LabRecover) != "ok" || j.finish(labEnvelope{}) != nil {
		t.Fatal("takeover refused")
	}
	// The restriction is durable across an agent restart.
	j.close()
	if j, err = openLabJournal(g); err != nil {
		t.Fatal(err)
	}
	defer j.close()
	for _, action := range []LabAction{LabPrepareMarker, LabControlKill, LabForeignCreate, LabResources} {
		if got := request("b", 2, action); got != "scope_invalid" {
			t.Fatal("recovery session may", action, got)
		}
	}
	if request("a", 2, LabIdentity) != "lease_conflict" {
		t.Fatal("dead controller returned")
	}
	if request("b", 2, LabMarkerCleanup) != "ok" || j.finish(labEnvelope{}) != nil || request("b", 2, LabRecover) != "sequence_invalid" || request("c", 1, LabRecover) != "ok" {
		t.Fatal("cleanup lease invalid")
	}
	if labActionKnown(LabRecover) {
		t.Fatal("takeover accepted as evidence")
	}
}

func TestRecoveryAgentAcceptsResourcesThatNeverExisted(t *testing.T) {
	g := testLabGuard(t)
	h, engine := newLabEngineFixture(t, g)
	foreign := LabRequest{Action: LabForeignRemove, Application: g.RunID + "-foreign"}
	marker := LabRequest{Action: LabMarkerCleanup, Application: g.RunID + "-marker", AppID: fixtureUUID, Generation: 1, Replicas: 1, Image: "a"}
	ctx := context.Background()
	if _, reason := h.perform(ctx, foreign); reason != "scope_invalid" {
		t.Fatal("campaign removal no longer needs its ledger", reason)
	}
	if _, reason := h.perform(ctx, LabRequest{Action: LabRecover}); reason != "ok" {
		t.Fatal(reason)
	}
	if o, reason := h.perform(ctx, foreign); reason != "ok" || !o.Absent {
		t.Fatal("absent foreign service unresolved", reason)
	}
	engine.foreign = map[string]any{}
	if _, reason := h.perform(ctx, foreign); reason != "owner_mismatch" || engine.foreign == nil {
		t.Fatal("unrecorded service was claimed", reason)
	}
	engine.mode = "absent"
	if o, reason := h.cleanupMarker(ctx, marker, LabObservation{}); reason != "ok" || !o.Absent {
		t.Fatal("marker that never existed unresolved", reason)
	}
	if err := os.Mkdir(filepath.Join(g.AppRoot, g.RunID), 0711); err != nil {
		t.Fatal(err)
	}
	if _, reason := h.cleanupMarker(ctx, marker, LabObservation{}); reason == "ok" {
		t.Fatal("directory without a ledger was accepted")
	}
}
