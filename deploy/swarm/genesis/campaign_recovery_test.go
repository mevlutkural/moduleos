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
	if r := runRecovery(t, o, evidence, nil); r.End != "incomplete" || m.apps[marker].ID != a.ID || !m.markerPrepared {
		t.Fatal("foreign incarnation or its directory removed", r)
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

func TestRecoveryRequiresTheCreatedIdentity(t *testing.T) {
	o, m, _, _ := recoveryFixture(t)
	// The intent is durable, but the run died before any create response.
	var transcript bytes.Buffer
	sink := &campaignSink{w: &transcript, run: o.Guard.RunID, clock: realCampaignClock{}, chunkFirst: 1}
	name, slug := o.Guard.RunID+"-replay", o.Guard.RunID+"-p1"
	for i, target := range []string{name, slug} {
		if err := sink.emit(CampaignEvent{Type: "live", Live: &LiveEvent{Schema: LiveVersion, RunID: o.Guard.RunID, Sequence: uint64(i + 1), Kind: "intent", Stage: "fixture_intent", Application: target}}); err != nil {
			t.Fatal(err)
		}
	}
	// Reading an application of someone else is an observation, not ownership.
	read := &APIProof{Schema: semanticVersion, Action: "read", Name: name, Method: "GET", Auth: "primary", Request: hashLab(nil), ETag: TagProof{fixtureUUID, 1}, HTTP: 200, HistoryCount: -1, App: &AppProof{ID: fixtureUUID, Project: fixtureUUID, Name: name, Generation: 1, Replicas: 1, Image: testDigest("image"), State: "pending", RunState: "running"}}
	if err := sink.emit(CampaignEvent{Type: "api", API: read}); err != nil {
		t.Fatal(err)
	}
	l, err := readRecoveryLedger(bytes.NewReader(transcript.Bytes()), o.Guard)
	if err != nil || l.apps[name] == nil || len(l.apps[name].ids) != 0 || len(l.projects) != 1 || l.projects[0].id != "" {
		t.Fatal("intent became an identity", err)
	}
	m.mu.Lock()
	m.apps[name] = replayApp{ID: fixtureUUID, ProjectID: fixtureUUID, Name: name, DesiredGeneration: 1}
	before, project := len(m.apps), m.projects[slug]
	m.mu.Unlock()
	if r := runRecovery(t, o, transcript.Bytes(), nil); r.End != "incomplete" || r.Applications != 0 || r.Projects != 0 || len(m.apps) != before || m.projects[slug] != project {
		t.Fatalf("unproven resources removed: %+v", r)
	}

	// A project that replaced the run's project keeps its slug, not its UUID.
	o, m, evidence, _ := recoveryFixture(t)
	m.mu.Lock()
	m.projects[slug] = "70000000-0000-4000-8000-000000000001"
	m.mu.Unlock()
	r := runRecovery(t, o, evidence, nil)
	if r.End != "incomplete" || len(r.Unresolved) != 1 || r.Unresolved[0] != slug || m.projects[slug] == "" {
		t.Fatalf("foreign project removed: %+v", r)
	}
}

func TestRecoveryFencesFaultsAcrossRestart(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	h, engine := newLabEngineFixture(t, g)
	h.nativeHost = func() bool { return true }
	h.native = &nativeFaultHost{h: h, key: key}
	s := &nativeState{Run: g.RunID, Scope: nativeScope(g), Scenario: DiskPressure, Lease: testDigest("lease"), OriginalBoot: testDigest("boot"), Stage: "prepared"}
	s.Allowed = []string{specHash(s.Before)}
	if err := h.native.persist(s); err != nil {
		t.Fatal(err)
	}
	request := func(op NativeOperation) NativeReceipt {
		r := NativeRequest{Schema: NativeVersion, Run: g.RunID, Operation: op, Scenario: DiskPressure, Nonce: strings.Repeat("a", 32), Lease: s.Lease}
		switch op {
		case NativePrepare:
			r.Lease = ""
		case NativePreflight, NativeFinalize:
			r.Lease, r.Scenario = "", ""
		case NativeConfigure, NativeInject:
			r.Arm = &WitnessArm{}
		}
		if !r.valid(g.RunID) {
			t.Fatal("invalid request fixture", op)
		}
		return h.native.execute(context.Background(), r)
	}
	// The takeover holds even when the control plane does not answer it.
	engine.mode = "engine"
	if _, reason := h.perform(context.Background(), LabRequest{Action: LabRecover}); reason != "engine_mismatch" {
		t.Fatal(reason)
	}
	for _, op := range []NativeOperation{NativePrepare, NativeConfigure, NativeInject, NativeResume, NativeCommit} {
		if r := request(op); r.Stage != "refused" || r.Reason != "scope_invalid" {
			t.Fatal("fault continued after takeover", op, r.Stage, r.Reason)
		}
	}
	if v, err := h.native.state(DiskPressure); err != nil || v.Stage != "prepared" || v.Arm != nil || engine.mutations != 0 {
		t.Fatal("refused request changed the fault journal", err)
	}
	if r := request(NativeReverse); r.Stage != "restored" {
		t.Fatal("recovery cannot reverse", r.Stage, r.Reason)
	}
}

func TestRecoveryRemovesHalfPreparedMarker(t *testing.T) {
	for _, state := range []string{"run_only", "unowned", "staged", "removed_marker", "foreign_file", "unseeded_file", "intent_only"} {
		t.Run(state, func(t *testing.T) {
			g := testLabGuard(t)
			h, engine := newLabEngineFixture(t, g)
			engine.mode = "absent"
			run := filepath.Join(g.AppRoot, g.RunID)
			fail := func(string, int, int) error { return os.ErrPermission }
			if state == "removed_marker" || state == "staged" {
				fail = func(string, int, int) error { return nil }
			}
			if state == "intent_only" {
				if saveMarkerLedger(g, "intent") != nil || os.Mkdir(run, 0711) != nil {
					t.Fatal("fixture")
				}
			} else if _, reason := prepareLabMarker(g, fail); (reason == "ok") != (state == "removed_marker" || state == "staged") {
				t.Fatal(reason)
			}
			switch state {
			case "run_only", "removed_marker":
				if err := os.Remove(filepath.Join(run, "marker")); err != nil {
					t.Fatal(err)
				}
			case "staged":
				if saveMarkerLedger(g, "prepared") != nil || os.WriteFile(filepath.Join(g.StateDir, "marker.next"), []byte("{"), 0600) != nil || saveMarkerLedger(g, "prepared") != nil {
					t.Fatal("abandoned staging file blocks the marker ledger")
				}
			case "foreign_file", "unseeded_file":
				name := map[string]string{"foreign_file": "data", "unseeded_file": "marker"}[state]
				if err := os.WriteFile(filepath.Join(run, "marker", name), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			marker := LabRequest{Action: LabMarkerCleanup, Application: g.RunID + "-marker", AppID: fixtureUUID, Generation: 1, Replicas: 1, Image: "a"}
			if _, reason := h.cleanupMarker(context.Background(), marker, LabObservation{}); reason == "ok" {
				t.Fatal("campaign cleanup accepted an unfinished marker")
			}
			h.recovery = true
			_, reason := h.cleanupMarker(context.Background(), marker, LabObservation{})
			_, err := os.Lstat(run)
			if state == "foreign_file" || state == "unseeded_file" || state == "intent_only" {
				if reason == "ok" || err != nil {
					t.Fatal("unproven resource removed", reason)
				}
				return
			}
			if reason != "ok" || !os.IsNotExist(err) {
				t.Fatal("marker left behind", reason, err)
			}
		})
	}
}
