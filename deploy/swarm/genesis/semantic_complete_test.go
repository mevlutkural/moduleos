package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// This is an explicitly synthetic protocol/clock model, NOT campaign evidence.
// It exercises the actual scheduler -> signed JSONL -> complete offline reader
// boundary for all seventeen mandatory cases, without any Engine or VM call.
type completeModelBackend struct {
	*signedModelBackend
	model                      *proofModel
	prefixFinish, omitFinalize bool
	omitAbsence                bool
	transcript                 *bytes.Buffer
	cleanupFacts               cleanupFacts
	afterReboot                bool
	fault                      string
	mode                       ControllerMode
	fastCases                  int
	fastAt                     time.Duration
}

func (b *completeModelBackend) prepare(_ context.Context, emit func(CampaignEvent) error) error {
	onTarget := b.g.controllerOnTarget()
	_, d := fullCampaignSlots(b.mode, onTarget)
	b.fastAt = b.mode.steadyWindow()
	raw, _ := json.Marshal(b.model.b)
	b.manifest = CampaignManifest{Mode: b.mode, Source: b.g.Source, Platform: b.g.Platform, Candidate: imageDigest(b.g.CandidateReference), Config: b.g.CandidateConfig, Scope: nativeScope(b.g), AgentPublic: b.g.Faults.AgentPublic, WitnessPublic: b.g.Faults.WitnessPublic, DurationNS: int64(d), Build: b.model.s.Build, Proof: hashLab(raw), Rubric: semanticRubric, ControllerOnTarget: onTarget, OmittedScenarios: omittedScenarios(onTarget)}
	b.manifest.RequestTimeoutNS = int64(time.Second)
	if e := emit(CampaignEvent{Type: "manifest", Manifest: &b.manifest}); e != nil {
		return e
	}
	w := b.witness(WitnessChallenge, campaignChunk{})
	w.Collector = b.model.s.Tools[toolRole("witness", b.g)].Digest
	b.resignWitness(&w)
	return emit(CampaignEvent{Type: "witness", Witness: &w})
}
func (b *completeModelBackend) resignWitness(r *WitnessReceipt) {
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.witnessKey, r.canonical()))
	b.previous = hashLab(r.canonical())
}
func (b *completeModelBackend) attest(_ context.Context, op WitnessOperation, c campaignChunk) (WitnessReceipt, error) {
	if op == WitnessFinish && b.prefixFinish {
		// An authentic signature over an earlier prefix is insufficient. Use a
		// genuine preceding chunk prefix rather than corrupting a signature.
		lines := bytes.Split(b.transcript.Bytes(), []byte{'\n'})
		var chunk []byte
		for n := c.First; n < c.Last; n++ {
			chunk = append(chunk, lines[n-1]...)
			chunk = append(chunk, '\n')
		}
		c.Last--
		c.Hash = hashLab(chunk)
		c.Tail = hashLab(lines[c.Last-1])
	}
	w := b.witness(op, c)
	w.Collector = b.model.s.Tools[toolRole("witness", b.g)].Digest
	b.resignWitness(&w)
	return w, nil
}
func (b *completeModelBackend) sample(ctx context.Context, j controllerJob) []ControllerRow {
	rows := b.signedModelBackend.sample(ctx, j)
	for i := range rows {
		if b.fault == "wan_latency" && rows[i].Lane == ReadLane {
			rows[i].LatencyNS = int64(264 * time.Millisecond)
		}
		if p := rows[i].ResourceReceipt; p != nil {
			// This synchronous virtual-clock model emits the same-slot resource
			// completion after the reboot hook. Model that post-recovery read,
			// rather than an old cached sample delivered after epoch promotion.
			slots, _ := fullCampaignSlots(ControllerFullRehearsal, false)
			rebootAt := time.Duration(0)
			for i, slot := range slots {
				if slot.action.Scenario == Reboot {
					rebootAt = time.Duration(slot.action.AtNS)
					if b.mode.eventDriven() {
						rebootAt = 24 * time.Hour
						if b.fastCases == i {
							rebootAt = b.fastAt
						}
					}
				}
			}
			if onTarget := b.g.controllerOnTarget(); !onTarget && (b.afterReboot || j.at >= rebootAt) {
				advanceModelBoot(&p.Observation)
				rows[i].Resources.Boot = p.Observation.Boot
				rows[i].Resources.Process = p.Observation.ControlProcess
				p.Observation.Resources = rows[i].Resources
			}
			p.Collector = b.model.s.Tools["agent-"+string(b.g.Platform)].Digest
			p.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.agentKey, canonicalLabReceipt(*p)))
		}
	}
	return rows
}
func (b *completeModelBackend) cleanup(_ context.Context, emit func(CampaignEvent) error) error {
	if b.omitFinalize {
		return nil
	}
	o := testLabObservation(b.g)
	if b.afterReboot {
		advanceModelBoot(&o)
	}
	n := signNative(NativeReceipt{Schema: NativeVersion, Run: b.g.RunID, Operation: NativeFinalize, Nonce: strings.Repeat("e", 32), Scope: nativeScope(b.g), Stage: "ready", Reason: "ok", Restored: true, Volume: b.g.NativeHost.DataVolume, Observation: &o, Collector: b.model.s.Tools["agent-"+string(b.g.Platform)].Digest}, b.agentKey)
	if e := emit(CampaignEvent{Type: "native", Native: &n}); e != nil {
		return e
	}
	s := &semanticModel{g: b.g, agent: b.agentKey, collector: b.model.s.Tools["agent-"+string(b.g.Platform)].Digest}
	keys := []string{}
	for k := range b.cleanupFacts.apps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		f := b.cleanupFacts.apps[k]
		if f.Absent {
			continue
		}
		s.delete(f.Name, f.ID, f.Generation)
	}
	marker := s.lab(LabMarkerCleanup, b.g.RunID+"-marker", fixtureUUID, 4, "a")
	marker.Observation.Absent = true
	s.addLab(marker)
	for _, e := range s.e {
		if b.fault == "deleting_reset" && e.API != nil && e.API.Action == "delete" && e.API.HTTP == 202 {
			if err := emit(e); err != nil {
				return err
			}
			extra := &semanticModel{g: b.g}
			extra.api(e.API.Name, "read", 200, e.API.IfMatch.ID, e.API.IfMatch.Generation+1)
			next := extra.e[0]
			next.API.App.State = "reconciling"
			next.Scenario = ""
			if err := emit(next); err != nil {
				return err
			}
			b.fault = "deleting_reset_emitted"
			continue
		}
		if b.omitAbsence && e.Lab != nil && e.Lab.Action == LabAbsent {
			b.omitAbsence = false
			continue
		}
		e.Scenario = ""
		if b.afterReboot && e.Lab != nil {
			advanceModelBoot(&e.Lab.Observation)
			e.Lab.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.agentKey, canonicalLabReceipt(*e.Lab)))
		}
		if err := emit(e); err != nil {
			return err
		}
	}
	return nil
}
func (b *completeModelBackend) scenario(_ context.Context, a ScheduledAction, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	s := semanticCaseFixture(b.g, b.agentKey, b.witnessKey, a.Scenario, b.model.s.Tools["agent-"+string(b.g.Platform)].Digest, b.model.s.Tools[toolRole("witness", b.g)].Digest, b.model.s.Build)
	seed, _ := json.Marshal(struct {
		Run    string          `json:"run"`
		Action ScheduledAction `json:"action"`
	}{b.g.RunID, a})
	proof := hashLab(seed)
	for _, event := range s.e {
		if a.Scenario == SocketLoss {
			if b.fault == "extra_socket_commit_task" && event.Native != nil && event.Native.Operation == NativeCommit {
				event.Native.Observation.ControlProcess = testDigest("unproved-third-process")
				event.Native.Observation.ControlTask = testDigest("unproved-third-task")
				*event.Native = signNative(*event.Native, b.agentKey)
			}
			if b.fault == "missing_maintenance" && event.Maintenance != nil {
				continue
			}
			if b.fault == "foreign_maintenance_lease" && event.Maintenance != nil {
				event.Maintenance.Ref.Lease = testDigest("foreign-lease")
			}
			if b.fault == "nonreplacement_task" && event.Native != nil && event.Native.Operation == NativeObserve && !event.Native.Injected {
				event.Native.Observation.ControlTask = testLabObservation(b.g).ControlTask
				*event.Native = signNative(*event.Native, b.agentKey)
			}
		}
		if b.fault == "unobserved_extra_boot" && a.Scenario == Reboot && event.Native != nil && event.Native.Operation == NativeInject {
			event.Native.Observation = nil
			event.Native.CurrentBoot = testDigest("unobserved-extra-boot")
			*event.Native = signNative(*event.Native, b.agentKey)
		}
		if b.afterReboot && b.fault != "old_boot_after_reboot" {
			if p := event.Lab; p != nil {
				advanceModelBoot(&p.Observation)
				p.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.agentKey, canonicalLabReceipt(*p)))
			}
		}
		if event.API != nil {
			b.cleanupFacts.api(event.API)
		}
		if event.Lab != nil {
			b.cleanupFacts.lab(event.Lab, b.g.RunID)
		}
		if event.Live != nil {
			b.cleanupFacts.live(event.Live, b.g.RunID)
			b.cleanupFacts.lab(event.Live.Lab, b.g.RunID)
		}
		if event.State != nil {
			b.cleanupFacts.lab(event.State.Runtime, b.g.RunID)
		}
		if w := event.Witness; w != nil {
			x := b.witness(w.Operation, campaignChunk{})
			x.Collector = w.Collector
			x.Arm = w.Arm
			if x.Arm != nil {
				x.Arm.Process = x.Process
				x.Arm.IssuedUTC = b.clock.at.UTC().Format(time.RFC3339Nano)
				x.Arm.ExpiresUTC = b.clock.at.Add(nativeBudget(a.Scenario)).UTC().Format(time.RFC3339Nano)
				x.Arm.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(b.witnessKey, x.Arm.canonical()))
			}
			req := WitnessRequest{Schema: WitnessVersion, Run: b.g.RunID, Operation: x.Operation, Nonce: x.Nonce, Scenario: a.Scenario, Lease: s.lease, Previous: x.Previous}
			raw, _ := json.Marshal(req)
			x.Request = hashLab(raw)
			b.resignWitness(&x)
			event.Witness = &x
		}
		b.clock.at = b.clock.at.Add(time.Millisecond)
		if event.Native != nil && event.Scenario == SocketLoss && (event.Native.Operation == NativeObserve || event.Native.Operation == NativeConfigure || event.Native.Operation == NativeInject || event.Native.Operation == NativeReverse) {
			event.NativeCapturedNS = int64(b.clock.at.Sub(b.start))
		}
		if event.Maintenance != nil {
			event.Maintenance.CapturedNS = int64(b.clock.at.Sub(b.start))
		}
		if e := emit(event); e != nil {
			return nil, e
		}
		proof = hashLab(append([]byte(proof), campaignProofPayload(event)...))
	}
	if a.Scenario == Reboot {
		b.afterReboot = true
	}
	b.fastCases++
	b.fastAt = fastNext(int64(b.clock.at.Sub(b.start)))
	r := []CampaignCaseReceipt{}
	for _, check := range a.Checks {
		r = append(r, CampaignCaseReceipt{a.Scenario, check, Pass, proof})
	}
	return r, nil
}

func advanceModelBoot(o *LabObservation) {
	o.Boot, o.ControlProcess, o.ControlTask, o.ControlContainer = testDigest("new-boot"), testDigest("reboot-process"), testDigest("reboot-task"), testDigest("reboot-container")
	// Scenario fixtures have local UTC counters. Post-reboot records in the
	// integrated synthetic timeline must not reset that clock to zero.
	o.ObservedUTC = semanticTestTime(100000)
}

func (s *semanticModel) api(name, action string, code int, id string, gen int64) *APIProof {
	p := &APIProof{Schema: semanticVersion, Name: name, Action: action, Method: map[string]string{"create": "POST", "read": "GET", "update": "PATCH", "delete": "DELETE", "scale": "POST", "deploy": "POST", "rollback": "POST", "history": "GET", "deployment": "GET"}[action], Auth: "primary", Request: hashLab(nil), HTTP: code, HistoryCount: -1}
	if code == 201 && action == "create" || code == 200 && action == "read" || code == 202 && action == "update" {
		p.App = &AppProof{ID: id, Project: deploymentUUID, Name: name, Generation: gen, Observed: gen, Replicas: 1, Image: imageDigest(s.g.FixtureA), ObservedImage: imageDigest(s.g.FixtureA), State: "running", RunState: "running"}
		p.ETag = TagProof{id, gen}
	}
	if action == "delete" {
		p.IfMatch = TagProof{id, gen}
	}
	s.add(CampaignEvent{Type: "api", API: p})
	return p
}
func (s *semanticModel) delete(name, id string, gen int64) {
	s.api(name, "delete", 202, id, gen)
	s.api(name, "read", 404, "", 0)
	r := s.lab(LabAbsent, name, id, gen, "a")
	r.Observation.Absent = true
	s.addLab(r)
}
func (s *semanticModel) marker(kind string, gen int64) *LabReceipt {
	r := s.lab(LabMarkerRead, s.g.RunID+"-marker", fixtureUUID, gen, kind)
	r.Observation.Marker = hashLab(markerContent(s.g.RunID))
	r.Observation.MarkerBytes = len(markerContent(s.g.RunID))
	r.Observation.Mount = hashLab([]byte(filepath.Join(s.g.AppRoot, s.g.RunID, "marker")))
	return r
}
func (s *semanticModel) probe(origin string, p ProbeID, status ProbeStatus, code int, b *ExpectedBuild) {
	s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: origin, Probe: p, HTTP: code, Status: status, Build: b}})
}
func (s *semanticModel) ack(name, id string, gen int64, kind, key string) *APIProof {
	p := s.api(name, "deploy", 202, "", 0)
	p.Image = imageDigest(map[string]string{"a": s.g.FixtureA, "b": s.g.FixtureB, "c": s.g.Faults.UncachedImage}[kind])
	p.Key = testDigest(key)
	p.Request = testDigest(kind + "command")
	p.IfMatch = TagProof{fixtureUUID, gen - 1}
	p.ETag = TagProof{fixtureUUID, gen}
	p.Ack = &acceptance{ID: id, Application: name, Generation: gen, Status: "accepted"}
	return p
}
func (s *semanticModel) detail(name string, d DeploymentProof) {
	p := s.api(name, "deployment", 200, "", 0)
	p.Target = d.ID
	p.Deployment = &d
}
func (s *semanticModel) history(name string, ds ...DeploymentProof) {
	p := s.api(name, "history", 200, "", 0)
	p.HistoryCount = len(ds)
	p.History = ds
}

func semanticCaseFixture(g LabGuard, a, w ed25519.PrivateKey, id ScenarioID, collector, watchdog string, build ExpectedBuild) *semanticModel {
	s := &semanticModel{g: g, id: id, agent: a, witness: w, collector: collector, watchdog: watchdog}
	if nativeScenario(id) {
		s = semanticNativeModel(g, a, w, id, collector, watchdog)
	}
	name := g.RunID + "-marker"
	switch id {
	case BindData:
		s.api(name, "create", 201, fixtureUUID, 1)
		r := s.marker("a", 1)
		r.Action = LabMarkerSeed
		s.addLab(r)
		s.addLab(s.lab(LabApplication, name, fixtureUUID, 1, "a"))
	case BaselineEarly, BaselineLate:
		for p := 0; p < 4; p++ {
			for a := 0; a < 3; a++ {
				name := fmt.Sprintf("%s-p%da%d", g.RunID, p, a)
				uid := fmt.Sprintf("40000000-0000-4000-8000-%012d", p*3+a+1)
				v := s.api(name, "read", 200, uid, 1)
				v.App.Project = fmt.Sprintf("60000000-0000-4000-8000-%012d", p+1)
				s.addLab(s.lab(LabApplication, name, uid, 1, "a"))
			}
		}
		s.addLab(s.lab(LabResources, "", "", 0, ""))
	case Concurrency:
		h2 := g.RunID + "-h2"
		s.api(h2, "create", 201, fixtureUUID, 1)
		p := s.api(h2, "update", 202, fixtureUUID, 2)
		p.IfMatch = TagProof{fixtureUUID, 1}
		p.OperationGeneration = 2
		for i := 0; i < 2; i++ {
			p = s.api(h2, "scale", 412, "", 0)
			p.IfMatch = TagProof{fixtureUUID, 1}
		}
		s.delete(h2, fixtureUUID, 2)
		s.api(h2, "create", 201, deploymentUUID, 1)
		p = s.api(h2, "scale", 412, "", 0)
		p.IfMatch = TagProof{fixtureUUID, 1}
		s.api(h2, "read", 200, deploymentUUID, 1)
		s.delete(h2, deploymentUUID, 1)
		for _, action := range []LabAction{LabForeignCreate, LabForeignInspect, LabForeignRemove} {
			r := s.lab(action, g.RunID+"-foreign", "", 0, "")
			r.Observation.Service = testDigest("foreign")
			r.Observation.Spec = testDigest("foreign-spec")
			r.Observation.Absent = action == LabForeignRemove
			s.addLab(r)
		}
		d1, d2, d3 := "70000000-0000-4000-8000-000000000001", "70000000-0000-4000-8000-000000000002", "70000000-0000-4000-8000-000000000003"
		s.ack(name, d1, 2, "a", "key-a")
		s.ack(name, d2, 3, "b", "key-b")
		s.ack(name, d2, 3, "b", "key-b")
		p = s.ack(name, d2, 3, "a", "key-b")
		p.HTTP = 409
		p.Ack = nil
		p = s.ack(name, d3, 4, "a", "rollback-key")
		p.Action = "rollback"
		p.Target = d1
		p.Image = ""
		var ds []DeploymentProof
		for i, d := range []string{d1, d2, d3} {
			kind := "a"
			stage := "deploy_a"
			if i == 1 {
				kind = "b"
				stage = "deploy_b"
			}
			if i == 2 {
				stage = "rollback"
			}
			image := imageDigest(g.FixtureA)
			if kind == "b" {
				image = imageDigest(g.FixtureB)
			}
			dp := DeploymentProof{ID: d, Generation: int64(i + 2), Status: "succeeded", Image: image, Resolved: image, Record: testDigest(d)}
			if i == 2 {
				dp.Rollback = d1
			}
			ds = append(ds, dp)
			s.detail(name, dp)
			r := s.lab(LabApplication, name, fixtureUUID, int64(i+2), kind)
			r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(a, canonicalLabReceipt(*r)))
			s.add(CampaignEvent{Type: "live", Live: &LiveEvent{Schema: LiveVersion, RunID: g.RunID, Kind: "assertion", Stage: stage, Verdict: Pass, Reason: "ok", Lab: r}})
			s.addLab(s.marker(kind, int64(i+2)))
		}
		s.history(name, ds...)
	case SSE:
		stream := 0
		add := func(stage, uid, reason string, code int, key string) {
			s.add(CampaignEvent{Type: "sse", SSE: &SSEProof{Schema: semanticVersion, Stage: stage, Stream: key, App: uid, HTTP: code, Reason: reason}})
		}
		open := func(uid, reason string) string {
			stream++
			key := fmt.Sprintf("%032x", stream)
			add("admitted", uid, reason, 200, key)
			return key
		}
		close := func(uid, key string) { add("end", uid, "cancelled", 0, key); add("closed", uid, "cancelled", 0, key) }
		x := open(fixtureUUID, "frame")
		y := open(fixtureUUID, "frame")
		add("rejected", fixtureUUID, "limit", 429, strings.Repeat("f", 32))
		close(fixtureUUID, x)
		x = open(fixtureUUID, "frame")
		close(fixtureUUID, x)
		close(fixtureUUID, y)
		keys := []string{open(fixtureUUID, "frame"), open(fixtureUUID, "frame"), open(deploymentUUID, "frame"), open(deploymentUUID, "frame")}
		third := "80000000-0000-4000-8000-000000000001"
		add("rejected", third, "limit", 429, strings.Repeat("f", 32))
		close(fixtureUUID, keys[0])
		z := open(third, "frame")
		close(third, z)
		close(fixtureUUID, keys[1])
		close(deploymentUUID, keys[2])
		close(deploymentUUID, keys[3])
		x = open(third, "slow")
		y = open(third, "slow")
		add("rejected", third, "limit", 429, strings.Repeat("f", 32))
		close(third, x)
		z = open(third, "frame")
		close(third, z)
		close(third, y)
	case ObserverPath:
		s.addLab(s.lab(LabIdentity, "", "", 0, ""))
		s.add(CampaignEvent{Type: "fault_intent"})
		s.phaseWithLab(Injection)
		s.probe("observed", LiveProbe, Unavailable, 0, nil)
		s.phaseWithLab(Impairment)
		for _, p := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
			var b *ExpectedBuild
			if p == VersionProbe {
				b = &build
			}
			s.probe("direct", p, Healthy, 200, b)
		}
		s.addLab(s.lab(LabIdentity, "", "", 0, ""))
		s.phaseWithLab(Restoration)
		s.probe("observed", LiveProbe, Healthy, 200, nil)
		s.addLab(s.lab(LabIdentity, "", "", 0, ""))
	case Crash, Shutdown:
		app := g.RunID + "-crash"
		if id == Shutdown {
			app = g.RunID + "-shutdown"
		}
		s.api(app, "create", 201, fixtureUUID, 1)
		if id == Crash {
			p := s.api(app, "scale", 202, "", 0)
			p.IfMatch = TagProof{fixtureUUID, 1}
			p.ETag = TagProof{fixtureUUID, 2}
			p.OperationGeneration = 2
		}
		if id == Shutdown {
			for _, key := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
				s.add(CampaignEvent{Type: "sse", SSE: &SSEProof{Schema: semanticVersion, Stage: "admitted", Stream: key, App: fixtureUUID, HTTP: 200, Reason: "frame"}})
			}
		}
		s.add(CampaignEvent{Type: "fault_intent"})
		if id == Shutdown {
			for _, key := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
				s.add(CampaignEvent{Type: "sse", SSE: &SSEProof{Schema: semanticVersion, Stage: "end", Stream: key, App: fixtureUUID, HTTP: 0, Reason: "remote_truncated"}})
				s.add(CampaignEvent{Type: "sse", SSE: &SSEProof{Schema: semanticVersion, Stage: "closed", Stream: key, App: fixtureUUID, HTTP: 0, Reason: "cancelled"}})
			}
		}
		action := LabControlKill
		if id == Shutdown {
			action = LabControlTerm
		}
		r := s.lab(action, "", "", 0, "")
		r.Observation.ControlStopped = true
		r.Observation.ControlExitKnown = true
		r.Observation.ControlExitCode = 0
		s.addLab(r)
		for _, phase := range []Kind{Injection, Impairment, Restoration} {
			s.add(CampaignEvent{Type: "fault", Fault: &CampaignFault{Phase: phase, Lab: r}})
		}
		r = s.lab(LabIdentity, "", "", 0, "")
		r.Observation.ControlProcess = testDigest("recovered-process")
		r.Observation.ControlTask = testDigest("recovered-task")
		r.Observation.ControlContainer = testDigest("recovered-container")
		s.addLab(r)
		gen := int64(1)
		if id == Crash {
			gen = 2
		}
		s.addLab(s.lab(LabApplication, app, fixtureUUID, gen, "a"))
		s.delete(app, fixtureUUID, gen)
	case LostResponse:
		name = g.RunID + "-replay"
		s.phaseWithLab(Injection)
		s.phaseWithLab(Impairment)
		s.api(name, "create", 201, fixtureUUID, 1)
		s.ack(name, deploymentUUID, 2, "a", "replay-key")
		s.phaseWithLab(Restoration)
		s.ack(name, deploymentUUID, 2, "a", "replay-key")
		s.history(name, DeploymentProof{ID: deploymentUUID, Generation: 2, Status: "succeeded", Image: imageDigest(g.FixtureA), Resolved: imageDigest(g.FixtureA), Record: testDigest("record")})
		s.addLab(s.lab(LabApplication, name, fixtureUUID, 2, "a"))
		s.delete(name, fixtureUUID, 2)
		r := ReplayResult{Schema: ReplayVersion, Outcome: "rehearsal", Qualification: NotQualified, End: "completed", Reason: "single_case_only", Correlation: strings.Repeat("a", 24), Converged: true, FixtureName: name, AppID: fixtureUUID, DeploymentID: deploymentUUID, GenerationBefore: 1, GenerationAfter: 2, HistoryCount: 1}
		for _, check := range []CheckID{UpstreamAccepted, ClientLostResponse, ReplaySingleEffect} {
			r.Receipts = append(r.Receipts, ReplayReceipt{Check: check, Verdict: Pass, UpstreamHTTP: 202, ClientEOF: true})
		}
		s.add(CampaignEvent{Type: "replay", Replay: &r})
	case SocketLoss:
		for i := 0; i < 3; i++ {
			s.probe("observed", LiveProbe, Healthy, 200, nil)
			s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "observed", Probe: ReadyProbe, HTTP: 503, Status: NotReady, Reason: "docker_unavailable"}})
		}
		p := s.api(g.RunID+"-socket", "scale", 202, "", 0)
		p.Request = hashLab([]byte(`{"replicas":2}`))
		p.IfMatch = TagProof{fixtureUUID, 1}
		p.ETag = TagProof{fixtureUUID, 2}
		p.OperationGeneration = 2
		r := s.lab(LabApplication, p.Name, fixtureUUID, 2, "a")
		r.Target.Replicas = 2
		r.Observation.Desired = 2
		r.Observation.Running = 2
		s.addLab(r)
		s.finish()
	case IngressLoss:
		s.probe("canary", directCanary, Healthy, 200, nil)
		s.probe("ingress", ingressCanary, Unavailable, 503, nil)
		s.finish()
		s.probe("ingress", ingressCanary, Healthy, 200, nil)
	case RegistryFailure:
		name = g.RunID + "-registry"
		old := deploymentUUID
		fresh := "90000000-0000-4000-8000-000000000001"
		terminal := DeploymentProof{ID: old, Generation: 2, Status: "failed", Image: imageDigest(g.Faults.UncachedImage), Record: testDigest("old-terminal")}
		success := DeploymentProof{ID: fresh, Generation: 3, Status: "succeeded", Image: imageDigest(g.Faults.UncachedImage), Resolved: imageDigest(g.Faults.UncachedImage), Record: testDigest("new-success")}
		s.ack(name, old, 2, "c", "old")
		s.detail(name, terminal)
		s.n(NativeReverse, "restored", true, false, true, g.NativeHost.DataVolume)
		s.phase(Restoration)
		s.addLab(s.lab(LabRuntimeSnapshot, name, fixtureUUID, 2, "c"))
		s.ack(name, old, 2, "c", "old")
		s.detail(name, terminal)
		s.addLab(s.lab(LabRuntimeSnapshot, name, fixtureUUID, 2, "c"))
		s.history(name, terminal)
		s.ack(name, fresh, 3, "c", "fresh")
		s.detail(name, success)
		s.detail(name, terminal)
		s.history(name, terminal, success)
		s.addLab(s.lab(LabApplication, name, fixtureUUID, 3, "c"))
		s.n(NativeCommit, "committed", true, false, true, g.NativeHost.DataVolume)
		s.w(WitnessRelease)
	case EngineRestart, Restore, Rotation, Reboot, DiskPressure:
		if id == Rotation {
			s.api(g.RunID+"-p0a0", "read", 200, fixtureUUID, 1).Auth = "replacement"
			s.api(g.RunID+"-p0a0", "read", 401, "", 0)
		}
		if id == Reboot {
			s.addLab(s.marker("a", 1))
		}
		if id == DiskPressure {
			name = g.RunID + "-disk"
			s.api(name, "read", 200, fixtureUUID, 1)
			s.addLab(s.lab(LabApplication, name, fixtureUUID, 1, "a"))
			s.api(name, "update", 503, "", 0)
			s.api(name, "read", 200, fixtureUUID, 1)
			s.afterRestoration = func() { s.addLab(s.lab(LabApplication, name, fixtureUUID, 1, "a")) }
		}
		s.finish()
	}
	return s
}
func (s *semanticModel) phaseWithLab(phase Kind) {
	r := s.lab(LabIdentity, "", "", 0, "")
	s.addLab(r)
	s.add(CampaignEvent{Type: "fault", Fault: &CampaignFault{Phase: phase, Lab: r}})
}

func TestCompleteSignedProducerTranscriptIncludesAllSemanticCases(t *testing.T) {
	if raceEnabled {
		t.Skip("single-goroutine transcript model; too slow under the race detector, covered by the ordinary test run")
	}
	m := newProofModel(t)
	_, a, w := nativeTestGuard(t)
	m.g.Faults.AgentPublic = base64.StdEncoding.EncodeToString(a.Public().(ed25519.PublicKey))
	m.g.Faults.WitnessPublic = base64.StdEncoding.EncodeToString(w.Public().(ed25519.PublicKey))
	m.s.AgentPublic = m.g.Faults.AgentPublic
	m.s.WitnessPublic = m.g.Faults.WitnessPublic
	m.b.Candidate = signProof(m.s, m.keys["candidate"])
	m.save(t)
	// Check each independent oracle as well as the integrated wire reader, so
	// failures identify the exact synthetic fixture rather than hiding a gate.
	for _, slot := range CampaignSchedule() {
		s := semanticCaseFixture(m.g, a, w, slot.Scenario, m.s.Tools["agent-"+string(m.g.Platform)].Digest, m.s.Tools["witness"].Digest, m.s.Build)
		if e := verifyCaseSemantics(m.g, slot.Scenario, s.e, s.collector, s.watchdog, m.s.Build); e != nil {
			t.Fatal(e)
		}
	}
	for _, fault := range []string{"valid", "fast_valid", "wan_latency", "deleting_reset", "finish_prefix", "missing_finalize", "missing_absence", "missing_maintenance", "foreign_maintenance_lease", "nonreplacement_task", "old_boot_after_reboot", "extra_socket_commit_task", "unobserved_extra_boot"} {
		t.Run(fault, func(t *testing.T) {
			mode := ControllerFullRehearsal
			if fault == "fast_valid" || fault == "wan_latency" || fault == "deleting_reset" {
				mode = ControllerFastRehearsal
			}
			clock := &campaignVirtualClock{at: m.at.Add(time.Minute)}
			var data bytes.Buffer
			b := &completeModelBackend{signedModelBackend: &signedModelBackend{campaignTestBackend: &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}, g: m.g, agentKey: a, witnessKey: w, clock: clock, start: clock.at}, model: m, transcript: &data, prefixFinish: fault == "finish_prefix", omitFinalize: fault == "missing_finalize", omitAbsence: fault == "missing_absence", fault: fault, mode: mode}
			o := ControllerOptions{Mode: mode, Campaign: &CampaignInputs{Guard: m.g}}
			result := runCampaignWorkers(context.Background(), o, b, &data, clock, func(f func()) { f() })
			if result.End != strings.ReplaceAll(string(mode), "-", "_")+"_completed" {
				t.Fatal("model producer failed", result.End)
			}
			r := VerifyCompleteCampaignEvidence(bytes.NewReader(data.Bytes()), m.g, mode, m.path, m.trustPath)
			if mode == ControllerFastRehearsal {
				gate := CheckCampaignGate(bytes.NewReader(data.Bytes()), m.g, mode, m.path, m.trustPath)
				switch fault {
				case "fast_valid":
					if gate.Status != "pass" || gate.Evidence.End != "fast_rehearsal_verified_not_qualified" {
						mm := newCampaignMetrics(mode, false)
						mm.canaries = true
						for _, line := range bytes.Split(data.Bytes(), []byte("\n")) {
							var ev CampaignEvent
							if json.Unmarshal(line, &ev) == nil {
								mm.observe(ev)
								if mm.invalid {
									t.Log("first invalid event", ev.Sequence, ev.Type, ev.Scenario, ev.ElapsedNS, ev.ScheduledNS, ev.Maintenance, ev.Native)
									break
								}
							}
						}
						t.Fatal(gate)
					}
					guardPath := filepath.Join(t.TempDir(), "guard.json")
					evidencePath := filepath.Join(filepath.Dir(guardPath), "prior.jsonl")
					rawGuard, _ := json.Marshal(m.g)
					if err := os.WriteFile(guardPath, rawGuard, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(evidencePath, data.Bytes(), 0600); err != nil {
						t.Fatal(err)
					}
					current := m.g
					current.RunID = "genesis-bbbbbbbbbbbbbbbb"
					faults := *m.g.Faults
					faults.CanaryBody = current.RunID
					faults.IngressBody = current.RunID
					current.Faults = &faults
					prior := CampaignInputs{Guard: current, RehearsalEvidence: evidencePath, RehearsalGuard: guardPath, CandidateBundle: m.path, ProofTrust: m.trustPath}
					candidate := VerifiedCandidate{Subject: m.s, Configuration: r.Configuration}
					if !verifyPriorRehearsal(prior, candidate) {
						t.Fatal("complete fast rehearsal refused at campaign gate")
					}
					prior.OnHostLanes = true
					if verifyPriorRehearsal(prior, candidate) {
						t.Fatal("changed latency placement reused rehearsal")
					}
				case "wan_latency":
					if gate.Status != "failed" || gate.Rubric != "campaign_latency_or_endpoint_failed" || gate.Progress.ReadP95NS != int64(264*time.Millisecond) {
						t.Fatal(gate)
					}
				case "deleting_reset":
					if gate.Status != "failed" || gate.Rubric != "pass" || gate.Evidence.Rule != "cleanup_facts_incomplete" || len(gate.Evidence.CleanupMissing) == 0 {
						t.Fatal(gate)
					}
				}
				return
			}
			if fault == "valid" {
				integrity := VerifyCampaignEvidence(bytes.NewReader(data.Bytes()), m.g, ControllerFullRehearsal)
				if integrity.End != "transcript_integrity_verified_not_qualified" || integrity.Qualification != NotQualified {
					t.Log("complete model lost positive integrity-only coverage", integrity)
				}
				if r.End != "full_rehearsal_verified_not_qualified" || r.Qualification != NotQualified {
					metrics := newCampaignMetrics(ControllerFullRehearsal, false)
					metrics.canaries = true
					for _, line := range bytes.Split(data.Bytes(), []byte("\n")) {
						var event CampaignEvent
						if len(line) == 0 {
							continue
						}
						if err := json.Unmarshal(line, &event); err != nil {
							t.Fatal(err)
						}
						invalid := metrics.invalid
						metrics.observe(event)
						if !invalid && metrics.invalid {
							t.Log("first invalid reducer event", event.Sequence, event.Type, event.Scenario)
							if event.Sample != nil {
								t.Log("sample detail", event.Sample.Lane, event.ScheduledNS, event.ElapsedNS, event.Sample.Status, event.Sample.Resources, "expected boot", metrics.baseBoot)
							}
						}
					}
					t.Log("metric result", metrics.evaluate())
					t.Fatalf("complete model: %+v", r)
				}
				if VerifyCompleteCampaignEvidence(bytes.NewReader(data.Bytes()), m.g, ControllerCampaign, m.path, m.trustPath).End != "invalid_evidence" {
					t.Fatal("accelerated model promoted to campaign")
				}
				if integrity.End != "transcript_integrity_verified_not_qualified" {
					t.Fatal("positive integrity-only reader failed")
				}
			} else if r.End != "invalid_evidence" || r.Qualification != NotQualified {
				t.Fatal("invalid cleanup/checkpoint accepted", r)
			}
		})
	}
}
