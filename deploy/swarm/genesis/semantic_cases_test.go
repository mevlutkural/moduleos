package genesis

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type semanticModel struct {
	g                   LabGuard
	id                  ScenarioID
	agent, witness      ed25519.PrivateKey
	e                   []CampaignEvent
	collector, watchdog string
	lease               string
	direct              bool
	afterRestoration    func()
}

func (s *semanticModel) add(e CampaignEvent) {
	e.Scenario = s.id
	e.ElapsedNS = int64(len(s.e)+1) * int64(time.Second)
	if e.Native != nil && s.id == SocketLoss && (e.Native.Operation == NativeObserve || e.Native.Operation == NativeConfigure || e.Native.Operation == NativeInject || e.Native.Operation == NativeReverse) {
		e.NativeCapturedNS = e.ElapsedNS
	}
	if e.Maintenance != nil {
		e.Maintenance.CapturedNS = e.ElapsedNS
	}
	if e.SSE != nil && e.SSE.Stage == "end" {
		e.SSE.UTC = semanticTestTime(len(s.e) + 1)
	}
	s.e = append(s.e, e)
}
func semanticTestTime(n int) string {
	return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second).Format(time.RFC3339Nano)
}
func (s *semanticModel) n(op NativeOperation, stage string, injected, impaired, restored bool, volume string) {
	if s.id == SocketLoss && (op == NativeConfigure || op == NativeReverse || op == NativeInject) {
		s.add(CampaignEvent{Type: "native_dispatch", Dispatch: &NativeDispatch{op, s.lease, strings.Repeat("a", 32)}})
	}
	o := testLabObservation(s.g)
	o.ObservedUTC = semanticTestTime(len(s.e) + 1)
	r := NativeReceipt{Schema: NativeVersion, Run: s.g.RunID, Operation: op, Scenario: s.id, Nonce: strings.Repeat("a", 32), Lease: s.lease, Scope: nativeScope(s.g), Stage: stage, Reason: "ok", OriginalSpec: testDigest("original-spec"), CurrentSpec: testDigest("current-spec"), OriginalBoot: o.Boot, CurrentBoot: o.Boot, Volume: volume, Collector: s.collector, Injected: injected, Impaired: impaired, Restored: restored, Uncached: true, WriteFailed: true, Observation: &o}
	if op == NativePrepare {
		switch s.id {
		case SocketLoss, IngressLoss, Restore, Rotation:
			r.CurrentSpec = r.OriginalSpec
		default:
			r.CurrentSpec = ""
		}
		r.Restored = s.id == RegistryFailure || s.id == IngressLoss
		r.Uncached = s.id == RegistryFailure
		r.WriteFailed = false
	} else if s.id == SocketLoss {
		if op == NativeReverse {
			s.direct = true
		}
		if s.direct {
			o.ControlProcess = testDigest("direct-process")
			o.ControlTask = testDigest("direct-task")
			o.ControlContainer = testDigest("direct-container")
			o.Mount = hashLab([]byte("/var/run/docker.sock"))
			r.CurrentSpec = r.OriginalSpec
		} else {
			o.ControlProcess = testDigest("relay-process")
			o.ControlTask = testDigest("relay-task")
			o.ControlContainer = testDigest("relay-container")
			o.Mount = hashLab([]byte(filepath.Join(s.g.StateDir, "docker-relay.sock")))
		}
	}
	if s.id == Restore && op != NativePrepare {
		r.Data = testDigest("verified-copy")
	}
	if s.id == Reboot && injected {
		r.CurrentBoot = testDigest("new-boot")
		r.Observation.Boot = r.CurrentBoot
		r.Observation.ControlProcess = testDigest("reboot-process")
		r.Observation.ControlTask = testDigest("reboot-task")
		r.Observation.ControlContainer = testDigest("reboot-container")
	}
	if s.id == DiskPressure && restored {
		r.Database = &DatabaseProof{"ok", 0, s.g.Faults.SchemaVersion}
	}
	r = signNative(r, s.agent)
	s.add(CampaignEvent{Type: "native", Native: &r})
}
func (s *semanticModel) phase(k Kind) {
	var n NativeReceipt
	for i := len(s.e) - 1; i >= 0; i-- {
		if s.e[i].Native != nil {
			n = *s.e[i].Native
			break
		}
	}
	s.add(CampaignEvent{Type: "fault", Fault: &CampaignFault{Phase: k, Native: &n}})
}
func (s *semanticModel) w(op WitnessOperation) {
	req := WitnessRequest{Schema: WitnessVersion, Run: s.g.RunID, Operation: op, Nonce: strings.Repeat("b", 32), Scenario: s.id, Lease: s.lease}
	b, _ := json.Marshal(req)
	r := WitnessReceipt{Schema: WitnessVersion, Run: s.g.RunID, Nonce: req.Nonce, Operation: op, Mode: ControllerFullRehearsal, Scope: nativeScope(s.g), Process: testDigest("observer"), Sequence: uint64(len(s.e) + 1), UTC: time.Now().UTC().Format(time.RFC3339Nano), Stage: "recorded", Request: hashLab(b), Collector: s.watchdog}
	if op == WitnessArmFault {
		now := time.Now()
		a := WitnessArm{Run: s.g.RunID, Scenario: s.id, Lease: s.lease, Scope: nativeScope(s.g), IssuedUTC: now.UTC().Format(time.RFC3339Nano), ExpiresUTC: now.Add(nativeBudget(s.id)).UTC().Format(time.RFC3339Nano), Process: r.Process}
		a.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.witness, a.canonical()))
		r.Arm = &a
	}
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.witness, r.canonical()))
	s.add(CampaignEvent{Type: "witness", Witness: &r})
}
func (s *semanticModel) lab(action LabAction, name, id string, gen int64, image string) *LabReceipt {
	o := testLabObservation(s.g)
	if s.id == Reboot {
		for i := len(s.e) - 1; i >= 0; i-- {
			if n := s.e[i].Native; n != nil && n.Observation != nil {
				p := n.Observation
				o.Boot, o.ControlProcess, o.ControlTask, o.ControlContainer = p.Boot, p.ControlProcess, p.ControlTask, p.ControlContainer
				break
			}
		}
	}
	o.ObservedUTC = semanticTestTime(len(s.e) + 1)
	if action == LabControlTerm || action == LabControlKill {
		o.ControlSignalUTC = semanticTestTime(4)
		o.ControlStoppedUTC = semanticTestTime(len(s.e) + 1)
	}
	if s.id == SocketLoss {
		o.ControlProcess = testDigest("relay-process")
	}
	o.Service = testDigest(name)
	o.Task = testDigest(name + fmt.Sprint(gen))
	o.Spec = testDigest(name + "spec")
	o.Generation = gen
	o.Desired = 1
	o.Running = 1
	o.Image = fixtureConfig(s.g, image)
	if action == LabRuntimeSnapshot {
		o.Generation = 1
		o.Image = s.g.FixtureConfigA
		o.Task = testDigest(name + "terminal-A")
	}
	r := &LabReceipt{Schema: LabVersion, RunID: s.g.RunID, Sequence: uint64(len(s.e) + 1), Action: action, Request: testDigest(fmt.Sprint(len(s.e))), Status: "observed", Reason: "ok", Observation: o, Collector: s.collector, Target: &LabTarget{Name: name, ID: id, Generation: gen, Replicas: 1, Image: image}}
	if name == "" {
		r.Target = nil
	}
	return r
}
func (s *semanticModel) addLab(r *LabReceipt) {
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.agent, canonicalLabReceipt(*r)))
	s.add(CampaignEvent{Type: "lab", Lab: r})
}
func (s *semanticModel) states(stage string) {
	for n := 0; n < 13; n++ {
		name := fmt.Sprintf("%s-p%da%d", s.g.RunID, n/3, n%3)
		if n == 12 {
			name = s.g.RunID + "-marker"
		}
		id := fmt.Sprintf("40000000-0000-4000-8000-%012d", n+1)
		if n == 12 {
			id = fixtureUUID
		}
		r := s.lab(LabApplication, name, id, 1, "a")
		for i := len(s.e) - 1; i >= 0; i-- {
			if n := s.e[i].Native; n != nil && n.Observation != nil {
				r.Observation.ControlProcess = n.Observation.ControlProcess
				r.Observation.ControlTask = n.Observation.ControlTask
				r.Observation.ControlContainer = n.Observation.ControlContainer
				r.Observation.Boot = n.Observation.Boot
				break
			}
		}
		r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.agent, canonicalLabReceipt(*r)))
		p := StateReceipt{Stage: stage, Application: name, ID: id, Project: deploymentUUID, Generation: 1, Observed: 1, Replicas: 1, Image: imageDigest(s.g.FixtureA), Intent: testDigest(name + "intent"), History: testDigest(name + "history"), Runtime: r}
		s.add(CampaignEvent{Type: "state", State: &p})
	}
}
func newSemanticNativeModel(t *testing.T, id ScenarioID) *semanticModel {
	g, a, w := nativeTestGuard(t)
	return semanticNativeModel(g, a, w, id, testDigest("agent"), testDigest("watchdog"))
}
func semanticNativeModel(g LabGuard, a, w ed25519.PrivateKey, id ScenarioID, collector, watchdog string) *semanticModel {
	s := &semanticModel{g: g, id: id, agent: a, witness: w, collector: collector, watchdog: watchdog, lease: testDigest(string(id) + "lease")}
	volume := ""
	if id == Restore || id == DiskPressure {
		volume = g.NativeHost.DataVolume
	}
	s.n(NativePrepare, "prepared", false, false, false, volume)
	s.w(WitnessArmFault)
	if id == SocketLoss || id == EngineRestart || id == Reboot || id == Restore || id == Rotation {
		s.maintenance(intentFreeze, "begin")
	}
	if id == EngineRestart || id == Restore || id == Rotation || id == Reboot || id == DiskPressure {
		s.states("before")
	}
	if id == SocketLoss {
		s.maintenance(relaySetup, "begin")
		s.n(NativeConfigure, "configured", false, false, false, "")
		s.n(NativeObserve, "configured", false, false, false, "")
		s.maintenance(relaySetup, "end")
	}
	s.n(NativeInject, "impaired", true, true, false, g.NativeHost.DataVolume)
	s.phase(Injection)
	s.phase(Impairment)
	return s
}
func (s *semanticModel) finish() {
	volume := s.g.NativeHost.DataVolume
	if s.id == Restore {
		volume = testDigest("distinct-restored-volume")
	}
	op := NativeReverse
	if s.id == SocketLoss {
		op = NativeResume
	}
	s.n(op, "restored", true, false, true, volume)
	s.phase(Restoration)
	if s.afterRestoration != nil {
		s.afterRestoration()
	}
	if s.id == EngineRestart || s.id == Restore || s.id == Rotation || s.id == Reboot || s.id == DiskPressure {
		s.states("after")
	}
	if s.id == SocketLoss {
		s.n(NativeObserve, "dependency_restored", true, false, true, volume)
		s.add(CampaignEvent{Type: "recovery_verified"})
		s.maintenance(directRestore, "begin")
		s.n(NativeReverse, "restored", true, false, true, volume)
		s.n(NativeObserve, "restored", true, false, true, volume)
		s.maintenance(directRestore, "end")
	}
	s.n(NativeCommit, "committed", true, false, true, volume)
	s.w(WitnessRelease)
	if s.id != SocketLoss {
		s.add(CampaignEvent{Type: "recovery_verified"})
	}
	if s.id == SocketLoss || s.id == EngineRestart || s.id == Reboot || s.id == Restore || s.id == Rotation {
		s.maintenance(intentFreeze, "end")
	}
}
func (s *semanticModel) maintenance(phase maintenancePhase, stage string) {
	s.add(CampaignEvent{Type: "maintenance", Maintenance: &CampaignMaintenance{Ref: MaintenanceRef{s.id, s.lease, phase}, Stage: stage}})
}
func (s *semanticModel) verify() error {
	return verifyCaseSemantics(s.g, s.id, s.e, s.collector, s.watchdog)
}

func TestIndependentScenarioReaderVerifiesEmbeddedNativeFaultSignature(t *testing.T) {
	s := newSemanticNativeModel(t, EngineRestart)
	s.finish()
	if err := s.verify(); err != nil {
		t.Fatal("fixture", err)
	}
	for i := range s.e {
		if s.e[i].Fault != nil && s.e[i].Fault.Native != nil {
			n := *s.e[i].Fault.Native
			n.Signature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
			s.e[i].Fault.Native = &n
			break
		}
	}
	if err := s.verify(); err == nil {
		t.Fatal("embedded native fault signature trusted without verification")
	}
}

func TestSemanticDiskProvesTheLastAcknowledgedPayload(t *testing.T) {
	for _, mode := range []string{"created", "created_changed", "created_unobserved", "accepted", "accepted_lost_value", "accepted_previous", "accepted_unproven", "created_unrestored", "created_replayed"} {
		t.Run(mode, func(t *testing.T) {
			s := newSemanticNativeModel(t, DiskPressure)
			name := s.g.RunID + "-disk"
			generation := int64(1)
			read := func() {
				s.add(CampaignEvent{Type: "api", API: &APIProof{Schema: semanticVersion, Action: "read", Method: "GET", Name: name, Auth: "primary", Request: hashLab(nil), HTTP: 200, HistoryCount: -1, ETag: TagProof{fixtureUUID, generation}, App: &AppProof{State: "running", RunState: "running", ID: fixtureUUID, Project: deploymentUUID, Name: name, Generation: generation, Image: imageDigest(s.g.FixtureA)}}})
			}
			var first *LabReceipt
			runtime := func(spec, environment string) {
				r := s.lab(LabApplication, name, fixtureUUID, generation, "a")
				r.Observation.Spec, r.Observation.Environment = testDigest(spec), environment
				r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.agent, canonicalLabReceipt(*r)))
				if first == nil {
					first = r
				}
				s.addLab(r)
			}
			update := func(entries, code int) {
				p := APIProof{Schema: semanticVersion, Action: "update", Method: "PATCH", Name: name, Auth: "primary", Request: hashLab(pressurePayload(s.g.RunID, entries)), HTTP: code, HistoryCount: -1, IfMatch: TagProof{fixtureUUID, generation}}
				if code == 202 {
					generation++
					p.ETag, p.OperationGeneration = TagProof{fixtureUUID, generation}, generation
					p.App = &AppProof{State: "pending", RunState: "running", ID: fixtureUUID, Project: deploymentUUID, Name: name, Generation: generation, Observed: generation - 1, Image: imageDigest(s.g.FixtureA)}
				}
				s.add(CampaignEvent{Type: "api", API: &p})
			}
			read()
			if mode != "created_unobserved" {
				runtime("created", "")
			}
			spec, environment := "created", ""
			if strings.HasPrefix(mode, "accepted") {
				update(1, 202)
				update(2, 202)
				read()
				spec, environment = "accepted", pressureEnvironment(s.g.RunID, 2)
				update(3, 500)
			} else {
				update(1, 500)
			}
			switch mode {
			case "created_changed":
				spec = "changed"
			case "accepted_lost_value":
				environment = environmentProof([]string{"OPS_CRASH=0", "OPS_MARKER=" + s.g.RunID})
			case "accepted_previous":
				environment = pressureEnvironment(s.g.RunID, 1)
			case "accepted_unproven":
				environment = ""
			}
			read()
			switch mode {
			case "created_unrestored": // seen only while the disk was still full
				runtime(spec, environment)
			case "created_replayed": // the signed receipt from before the fault
				s.afterRestoration = func() { s.addLab(first) }
			default:
				s.afterRestoration = func() { runtime(spec, environment) }
			}
			s.finish()
			if e := s.verify(); (e == nil) != (mode == "created" || mode == "accepted") {
				t.Fatal(e)
			}
		})
	}
}

func TestSemanticNativeRestorationRequiresObservedStateAndIndependentLease(t *testing.T) {
	for _, id := range []ScenarioID{EngineRestart, Restore, Rotation, Reboot, DiskPressure} {
		t.Run(string(id), func(t *testing.T) {
			s := newSemanticNativeModel(t, id)
			if id == Rotation {
				s.add(CampaignEvent{Type: "api", API: &APIProof{Schema: semanticVersion, Action: "read", Method: "GET", Name: s.g.RunID + "-p0a0", Auth: "replacement", Request: hashLab(nil), HTTP: 200, HistoryCount: -1, ETag: TagProof{fixtureUUID, 1}, App: &AppProof{State: "running", RunState: "running", ID: fixtureUUID, Project: deploymentUUID, Name: s.g.RunID + "-p0a0", Generation: 1, Image: imageDigest(s.g.FixtureA)}}})
				s.add(CampaignEvent{Type: "api", API: &APIProof{Schema: semanticVersion, Action: "read", Method: "GET", Name: s.g.RunID + "-p0a0", Auth: "primary", Request: hashLab(nil), HTTP: 401, HistoryCount: -1}})
			}
			if id == Reboot {
				r := s.lab(LabMarkerRead, s.g.RunID+"-marker", fixtureUUID, 1, "a")
				r.Observation.Marker = hashLab(markerContent(s.g.RunID))
				r.Observation.MarkerBytes = len(markerContent(s.g.RunID))
				r.Observation.Mount = hashLab([]byte(filepath.Join(s.g.AppRoot, s.g.RunID, "marker")))
				s.addLab(r)
			}
			if id == DiskPressure {
				p := APIProof{Schema: semanticVersion, Action: "read", Method: "GET", Name: s.g.RunID + "-disk", Auth: "primary", Request: hashLab(nil), HTTP: 200, HistoryCount: -1, ETag: TagProof{fixtureUUID, 1}, App: &AppProof{State: "running", RunState: "running", ID: fixtureUUID, Project: deploymentUUID, Name: s.g.RunID + "-disk", Generation: 1, Image: imageDigest(s.g.FixtureA)}}
				s.add(CampaignEvent{Type: "api", API: &p})
				s.addLab(s.lab(LabApplication, p.Name, fixtureUUID, 1, "a"))
				q := p
				q.Action = "update"
				q.Method = "PATCH"
				q.HTTP = 503
				q.App = nil
				q.IfMatch = p.ETag
				s.add(CampaignEvent{Type: "api", API: &q})
				s.add(CampaignEvent{Type: "api", API: &p})
				s.afterRestoration = func() { s.addLab(s.lab(LabApplication, p.Name, fixtureUUID, 1, "a")) }
			}
			s.finish()
			if e := s.verify(); e != nil {
				t.Fatal(e)
			}
			for _, fault := range []string{"no_snapshot", "wrong_state", "missing_watchdog", "missing_effect", "invalid_signature", "wrong_collector", "missing_recovery", "before_after_injection", "after_before_restore", "snapshot_wrong_process"} {
				t.Run(fault, func(t *testing.T) {
					original := s.e
					data, _ := json.Marshal(original)
					var altered []CampaignEvent
					json.Unmarshal(data, &altered)
					for i, e := range altered {
						switch fault {
						case "before_after_injection", "after_before_restore":
							stage := "before"
							if fault == "after_before_restore" {
								stage = "after"
							}
							if e.State != nil && e.State.Stage == stage {
								for j, v := range altered {
									if fault == "before_after_injection" && v.Native != nil && v.Native.Operation == NativeInject || fault == "after_before_restore" && v.Fault != nil && v.Fault.Phase == Impairment {
										altered[i], altered[j] = altered[j], altered[i]
										for k := range altered {
											altered[k].ElapsedNS = int64(k+1) * int64(time.Second)
										}
										goto changed
									}
								}
							}
						case "snapshot_wrong_process":
							if e.State != nil {
								r := *e.State.Runtime
								r.Observation.ControlProcess = testDigest("another-process")
								r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.agent, canonicalLabReceipt(r)))
								altered[i].State.Runtime = &r
								goto changed
							}
						case "no_snapshot":
							if e.State != nil {
								altered = append(altered[:i], altered[i+1:]...)
								goto changed
							}
						case "wrong_state":
							if e.State != nil && e.State.Stage == "after" {
								altered[i].State.Intent = testDigest("changed")
								goto changed
							}
						case "missing_watchdog":
							if e.Witness != nil {
								altered = append(altered[:i], altered[i+1:]...)
								goto changed
							}
						case "missing_effect":
							if e.Native != nil && e.Native.Operation == NativeInject {
								altered = append(altered[:i], altered[i+1:]...)
								goto changed
							}
						case "invalid_signature":
							if e.Native != nil {
								altered[i].Native.Signature = "invalid"
								goto changed
							}
						case "wrong_collector":
							if e.Native != nil {
								n := *e.Native
								n.Collector = testDigest("other")
								n = signNative(n, s.agent)
								altered[i].Native = &n
								goto changed
							}
						case "missing_recovery":
							if e.Native != nil && e.Native.Operation == NativeCommit {
								altered = append(altered[:i], altered[i+1:]...)
								goto changed
							}
						}
					}
				changed:
					if verifyCaseSemantics(s.g, id, altered, s.collector, s.watchdog) == nil {
						t.Fatal("unobserved case accepted")
					}
				})
			}
		})
	}
}

func TestSemanticMissingEveryCaseAndFakeSummaryFailClosed(t *testing.T) {
	if len(missingSemanticOracles()) != 0 {
		t.Fatal("missing static registration")
	}
	g, _, _ := nativeTestGuard(t)
	for _, a := range CampaignSchedule() {
		for _, e := range [][]CampaignEvent{nil, {{Type: "check", Scenario: a.Scenario, Receipt: &CampaignCaseReceipt{Scenario: a.Scenario, Check: a.Checks[0], Verdict: Pass, Proof: testDigest("operator-says-pass")}}}} {
			if verifyCaseSemantics(g, a.Scenario, e, testDigest("agent"), testDigest("watchdog")) == nil {
				t.Fatalf("summary-only case %s accepted", a.Scenario)
			}
		}
	}
}

func TestCompleteEvidenceDoesNotPromoteOldSignedModel(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	for _, mode := range []ControllerMode{ControllerCampaign, ControllerFullRehearsal} {
		r := VerifyCompleteCampaignEvidence(strings.NewReader(""), g, mode, "missing", "missing")
		if r.Qualification != NotQualified || r.End != "invalid_evidence" {
			t.Fatal("missing proof accepted")
		}
	}
	o := ControllerOptions{Mode: ControllerCampaign, Campaign: &CampaignInputs{Guard: g}}
	r := RunCampaign(context.Background(), o, io.Discard)
	if r.End != "preflight_refused" || r.Qualification != NotQualified {
		t.Fatal("unreadable writer accepted")
	}
}

func TestSemanticSocketAndIngressRequireActualScopedObservations(t *testing.T) {
	for _, id := range []ScenarioID{SocketLoss, IngressLoss} {
		t.Run(string(id), func(t *testing.T) {
			s := newSemanticNativeModel(t, id)
			if id == SocketLoss {
				for i := 0; i < 3; i++ {
					s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "observed", Probe: LiveProbe, HTTP: 200, Status: Healthy}})
					s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "observed", Probe: ReadyProbe, HTTP: 503, Status: NotReady, Reason: "docker_unavailable"}})
				}
				s.add(CampaignEvent{Type: "api", API: &APIProof{Schema: semanticVersion, Name: s.g.RunID + "-socket", Action: "scale", Method: "POST", Auth: "primary", Request: hashLab([]byte(`{"replicas":2}`)), IfMatch: TagProof{fixtureUUID, 1}, ETag: TagProof{fixtureUUID, 2}, OperationGeneration: 2, HTTP: 202, HistoryCount: -1}})
				r := s.lab(LabApplication, s.g.RunID+"-socket", fixtureUUID, 2, "a")
				r.Target.Replicas = 2
				r.Observation.Desired = 2
				r.Observation.Running = 2
				s.addLab(r)
			} else {
				s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "canary", Probe: directCanary, HTTP: 200, Status: Healthy}})
				s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "ingress", Probe: ingressCanary, HTTP: 503, Status: Unavailable}})
			}
			s.finish()
			if id == IngressLoss {
				s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "ingress", Probe: ingressCanary, HTTP: 200, Status: Healthy}})
			}
			if e := s.verify(); e != nil {
				t.Fatal(e)
			}
			for _, fault := range []string{"missing_probe", "wrong_reason", "wrong_runtime"} {
				t.Run(fault, func(t *testing.T) {
					data, _ := json.Marshal(s.e)
					var changed []CampaignEvent
					json.Unmarshal(data, &changed)
					for i, e := range changed {
						if fault == "missing_probe" && e.Probe != nil && (e.Probe.Probe == ReadyProbe || e.Probe.Probe == ingressCanary) {
							changed = append(changed[:i], changed[i+1:]...)
							i--
							break
						}
						if fault == "wrong_reason" && e.Probe != nil && (e.Probe.Probe == ReadyProbe || e.Probe.Probe == ingressCanary) {
							if id == SocketLoss {
								changed[i].Probe.Reason = "database_unavailable"
							} else {
								changed[i].Probe.Status = IdentityMismatch
							}
							break
						}
						if fault == "wrong_runtime" && e.Native != nil && (id == SocketLoss && e.Native.Operation == NativeResume || id == IngressLoss && e.Native.Operation == NativeCommit) {
							n := *e.Native
							n.Observation.ControlProcess = testDigest("unexpected-process")
							n = signNative(n, s.agent)
							changed[i].Native = &n
							break
						}
					}
					if verifyCaseSemantics(s.g, id, changed, s.collector, s.watchdog) == nil {
						t.Fatal("missing native oracle accepted")
					}
				})
			}
		})
	}
}

func TestSemanticRegistryRequiresTerminalBeforeRestoreAndUnchangedReplay(t *testing.T) {
	s := newSemanticNativeModel(t, RegistryFailure)
	name := s.g.RunID + "-registry"
	image := imageDigest(s.g.Faults.UncachedImage)
	oldID, newID := deploymentUUID, "90000000-0000-4000-8000-000000000001"
	ack := func(id string, generation int64, key string) {
		p := APIProof{Schema: semanticVersion, Action: "deploy", Name: name, Method: "POST", Auth: "primary", Request: testDigest("same-command-body"), Key: testDigest(key), IfMatch: TagProof{fixtureUUID, generation - 1}, ETag: TagProof{fixtureUUID, generation}, HTTP: 202, Image: image, HistoryCount: -1, Ack: &acceptance{ID: id, Application: name, Generation: generation, Status: "accepted"}}
		s.add(CampaignEvent{Type: "api", API: &p})
	}
	terminal := DeploymentProof{ID: oldID, Generation: 2, Status: "failed", Image: image, Record: testDigest("immutable-old-record")}
	fresh := DeploymentProof{ID: newID, Generation: 3, Status: "succeeded", Image: image, Resolved: image, Record: testDigest("fresh-record")}
	detail := func(d DeploymentProof) {
		p := APIProof{Schema: semanticVersion, Action: "deployment", Name: name, Method: "GET", Auth: "primary", Request: hashLab(nil), HTTP: 200, HistoryCount: -1, Target: d.ID, Deployment: &d}
		s.add(CampaignEvent{Type: "api", API: &p})
	}
	history := func(d ...DeploymentProof) {
		p := APIProof{Schema: semanticVersion, Action: "history", Name: name, Method: "GET", Auth: "primary", Request: hashLab(nil), HTTP: 200, HistoryCount: len(d), History: d}
		s.add(CampaignEvent{Type: "api", API: &p})
	}
	ack(oldID, 2, "old-key")
	detail(terminal)
	s.n(NativeReverse, "restored", true, false, true, s.g.NativeHost.DataVolume)
	s.phase(Restoration)
	s.addLab(s.lab(LabRuntimeSnapshot, name, fixtureUUID, 2, "c"))
	ack(oldID, 2, "old-key")
	detail(terminal)
	s.addLab(s.lab(LabRuntimeSnapshot, name, fixtureUUID, 2, "c"))
	history(terminal)
	ack(newID, 3, "fresh-key")
	detail(fresh)
	detail(terminal)
	history(terminal, fresh)
	s.addLab(s.lab(LabApplication, name, fixtureUUID, 3, "c"))
	s.n(NativeCommit, "committed", true, false, true, s.g.NativeHost.DataVolume)
	s.w(WitnessRelease)
	if e := s.verify(); e != nil {
		t.Fatal(e)
	}
	for _, fault := range []string{"changed_terminal", "same_new_id", "wrong_history", "replay_before_restore", "successful_old", "missing_runtime_snapshot", "changed_runtime_snapshot"} {
		t.Run(fault, func(t *testing.T) {
			data, _ := json.Marshal(s.e)
			var changed []CampaignEvent
			json.Unmarshal(data, &changed)
			if fault == "missing_runtime_snapshot" || fault == "changed_runtime_snapshot" {
				seen := 0
				for i, e := range changed {
					if e.Lab != nil && e.Lab.Action == LabRuntimeSnapshot {
						seen++
						if seen == 2 {
							if fault == "missing_runtime_snapshot" {
								changed = append(changed[:i], changed[i+1:]...)
							} else {
								e.Lab.Observation.Task = testDigest("unrequested-effect")
								e.Lab.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.agent, canonicalLabReceipt(*e.Lab)))
							}
							break
						}
					}
				}
				if verifyCaseSemantics(s.g, s.id, changed, s.collector, s.watchdog) == nil {
					t.Fatal("missing/changed signed runtime replay proof accepted")
				}
				return
			}
			for i, e := range changed {
				p := e.API
				if p == nil {
					continue
				}
				switch fault {
				case "changed_terminal":
					if p.Deployment != nil && p.Deployment.ID == oldID && i > 10 {
						p.Deployment.Record = testDigest("changed")
						goto edited
					}
				case "same_new_id":
					if p.Ack != nil && p.Ack.ID == newID {
						p.Ack.ID = oldID
						goto edited
					}
				case "wrong_history":
					if p.HistoryCount == 2 {
						p.History[1] = p.History[0]
						goto edited
					}
				case "replay_before_restore":
					if p.Ack != nil && p.Ack.ID == oldID && i > 8 {
						for j, v := range changed {
							if v.Fault != nil && v.Fault.Phase == Restoration {
								changed[i], changed[j] = changed[j], changed[i]
								for k := range changed {
									changed[k].ElapsedNS = int64(k+1) * int64(time.Second)
								}
								goto edited
							}
						}
					}
				case "successful_old":
					if p.Deployment != nil && p.Deployment.ID == oldID {
						p.Deployment.Status = "succeeded"
						goto edited
					}
				}
			}
		edited:
			if verifyCaseSemantics(s.g, s.id, changed, s.collector, s.watchdog) == nil {
				t.Fatal("registry invariant not enforced")
			}
		})
	}
}
