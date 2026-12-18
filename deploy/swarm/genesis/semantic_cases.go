package genesis

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"
)

const semanticRubric = "genesis-semantic-oracles-v2"

// The oracle consumes observations, not the hook's check/pass summary. Both
// the live runner and offline verifier use this code. All signatures must have
// been checked before use; verifyCaseSemantics also checks them defensively.
type caseFacts struct {
	g      LabGuard
	id     ScenarioID
	events []CampaignEvent
	api    []*APIProof
	lab    []*LabReceipt
	probe  []*ProbeProof
	build  ExpectedBuild
}

type semanticFailure struct {
	id    ScenarioID
	stage string
}

func (e *semanticFailure) Error() string {
	return fmt.Sprintf("scenario_observation_invalid:%s:%s", e.id, e.stage)
}
func semanticError(id ScenarioID, stage string) error { return &semanticFailure{id, stage} }
func (f caseFacts) err(stage string) error            { return semanticError(f.id, stage) }
func (f caseFacts) apps(name, action string, code int) []*APIProof {
	out := []*APIProof{}
	for _, p := range f.api {
		if p.Name == name && (action == "" || p.Action == action) && (code == 0 || p.HTTP == code) {
			out = append(out, p)
		}
	}
	return out
}
func (f caseFacts) labs(action LabAction, name string) []*LabReceipt {
	out := []*LabReceipt{}
	for _, p := range f.lab {
		if p.Action == action && (name == "" || p.Target != nil && p.Target.Name == name) {
			out = append(out, p)
		}
	}
	return out
}
func (f caseFacts) live(stage string) *LiveEvent {
	for _, e := range f.events {
		if e.Live != nil && e.Live.Stage == stage {
			return e.Live
		}
	}
	return nil
}
func fixtureConfig(g LabGuard, kind string) string {
	switch kind {
	case "a":
		return g.FixtureConfigA
	case "b":
		return g.FixtureConfigB
	case "c":
		if g.Faults != nil {
			return g.Faults.UncachedConfig
		}
	}
	return ""
}
func (f caseFacts) runtime(name, id string, generation int64, kind string) bool {
	for _, r := range f.labs(LabApplication, name) {
		t, o := r.Target, r.Observation
		if t != nil && t.ID == id && t.Generation == generation && t.Image == kind && o.Generation == generation && o.Image == fixtureConfig(f.g, kind) && o.Desired == t.Replicas && o.Running == t.Replicas && digest.MatchString(o.Task) && digest.MatchString(o.Service) && digest.MatchString(o.Spec) {
			return true
		}
	}
	return false
}
func (f caseFacts) marker(kind string) error {
	name := f.g.RunID + "-marker"
	found := false
	for _, r := range f.labs(LabMarkerRead, name) {
		o, t := r.Observation, r.Target
		if t.Image != kind {
			continue
		}
		found = true
		if o.Marker != hashLab(markerContent(f.g.RunID)) || o.MarkerBytes != len(markerContent(f.g.RunID)) || o.Mount != hashLab([]byte(filepath.Join(f.g.AppRoot, f.g.RunID, "marker"))) || o.Image != fixtureConfig(f.g, kind) || o.Generation != t.Generation || o.Running != 1 || !digest.MatchString(o.Task) {
			return f.err("bind_marker")
		}
	}
	if !found {
		return f.err("bind_marker_missing")
	}
	return nil
}
func (f caseFacts) finalized(name, id string) bool {
	deleted := false
	missing := false
	absent := false
	for _, p := range f.apps(name, "", 0) {
		if p.Action == "delete" && p.HTTP == 202 && p.IfMatch.ID == id {
			deleted = true
		}
		if deleted && p.Action == "read" && p.HTTP == 404 {
			missing = true
		}
	}
	for _, r := range f.lab {
		if (r.Action == LabAbsent || r.Action == LabNoRuntime) && r.Target != nil && r.Target.ID == id && r.Target.Name == name && r.Observation.Absent {
			absent = true
		}
	}
	return deleted && missing && absent
}

func verifyCaseSemantics(g LabGuard, id ScenarioID, events []CampaignEvent, agentCollector, witnessCollector string, build ...ExpectedBuild) error {
	f := caseFacts{g: g, id: id, events: events}
	if len(build) == 1 {
		f.build = build[0]
	}
	if g.Faults == nil || len(events) == 0 || len(events) > 4096 || !digest.MatchString(agentCollector) || !digest.MatchString(witnessCollector) {
		return f.err("collector")
	}
	var last int64
	seenLab := map[string]bool{}
	addLab := func(r *LabReceipt) bool {
		if r == nil {
			return true
		}
		o := r.Observation
		if !verifyLabSignature(*r, g.Faults.AgentPublic) || r.Collector != agentCollector || r.Status != "observed" || r.Reason != "ok" || r.RunID != g.RunID || o.Platform != g.Platform || o.Source != g.Source || o.ControlImage != g.CandidateConfig || o.CandidateManifest != imageDigest(g.CandidateReference) || o.Engine != hashLab([]byte(g.EngineID)) {
			return false
		}
		if r.Target != nil {
			t := r.Target
			if !controllerOwnedName(t.Name, g.RunID) {
				return false
			}
			if t.ID != "" && (!uuidText.MatchString(t.ID) || t.Generation < 1 || fixtureConfig(g, t.Image) == "") {
				return false
			}
		}
		key := r.Request + "|" + r.Signature
		if !seenLab[key] {
			f.lab = append(f.lab, r)
			seenLab[key] = true
		}
		return true
	}
	for _, e := range events {
		if e.Scenario != id || e.ElapsedNS < last || !validCampaignEvent(e, g.RunID) {
			return f.err("event")
		}
		last = e.ElapsedNS
		if e.API != nil {
			f.api = append(f.api, e.API)
		}
		if e.Probe != nil {
			if e.Probe.Status == IdentityMismatch || e.Probe.Status == InvalidResponse {
				return f.err("public_identity")
			}
			if e.Probe.Status == Healthy && e.Probe.Probe == VersionProbe && !sameJSON(e.Probe.Build, f.build) {
				return f.err("public_identity")
			}
			f.probe = append(f.probe, e.Probe)
		}
		if !addLab(e.Lab) {
			return f.err("runtime_signature")
		}
		if e.Live != nil {
			if (e.Live.Kind == "assertion" && e.Live.Verdict != Pass) || !addLab(e.Live.Lab) {
				return f.err("live_observation")
			}
		}
		if e.Fault != nil && !addLab(e.Fault.Lab) {
			return f.err("fault_observation")
		}
		if e.Fault != nil && e.Fault.Native != nil {
			n := e.Fault.Native
			if !n.verify(g.Faults.AgentPublic) || n.Collector != agentCollector || n.Run != g.RunID || n.Scope != nativeScope(g) || n.Scenario != id || n.Reason != "ok" {
				return f.err("fault_native_signature")
			}
		}
		if e.State != nil && !addLab(e.State.Runtime) {
			return f.err("state_observation")
		}
		if e.Native != nil && (!e.Native.verify(g.Faults.AgentPublic) || e.Native.Collector != agentCollector) {
			return f.err("native_signature")
		}
		if e.Witness != nil && (!e.Witness.verify(g.Faults.WitnessPublic) || e.Witness.Collector != witnessCollector) {
			return f.err("witness_signature")
		}
	}
	if id != BindData && len(f.labs(LabMarkerSeed, "")) != 0 {
		return f.err("marker_reseed")
	}
	if nativeScenario(id) {
		if e := f.native(); e != nil {
			return e
		}
	}
	switch id {
	case BindData:
		seeds := f.labs(LabMarkerSeed, g.RunID+"-marker")
		created := f.apps(g.RunID+"-marker", "create", 201)
		if len(seeds) != 1 || len(created) != 1 || created[0].App.Generation != 1 {
			return f.err("marker_seed_count")
		}
		s := seeds[0]
		if s.Target == nil || s.Target.ID != created[0].App.ID || s.Observation.Marker != hashLab(markerContent(g.RunID)) || s.Observation.MarkerBytes != len(markerContent(g.RunID)) || s.Observation.Mount != hashLab([]byte(filepath.Join(g.AppRoot, g.RunID, "marker"))) || !f.runtime(s.Target.Name, s.Target.ID, 1, "a") {
			return f.err("marker_seed")
		}
	case BaselineEarly, BaselineLate:
		return f.baseline()
	case Concurrency:
		if e := f.concurrency(); e != nil {
			return e
		}
		return f.deployments()
	case SSE:
		return f.streams(false)
	case LostResponse:
		return f.replay()
	case Crash:
		name := g.RunID + "-crash"
		a := f.apps(name, "create", 201)
		acks := f.apps(name, "scale", 202)
		if len(a) != 1 || len(acks) != 1 || acks[0].IfMatch != (TagProof{a[0].App.ID, 1}) || acks[0].OperationGeneration != 2 || !f.runtime(name, a[0].App.ID, 2, "a") || !f.finalized(name, a[0].App.ID) {
			return f.err("durable_acknowledgement")
		}
		return f.control(LabControlKill)
	case Shutdown:
		if e := f.streams(true); e != nil {
			return e
		}
		return f.control(LabControlTerm)
	case ObserverPath:
		return f.observer()
	case RegistryFailure:
		return f.registry()
	case SocketLoss:
		return f.socket()
	case EngineRestart, Restore, Rotation, Reboot, DiskPressure:
		if e := f.states(); e != nil {
			return e
		}
		if id == Rotation {
			old, new := false, false
			for _, p := range f.api {
				if p.Action == "read" && p.Auth == "primary" && p.HTTP == 401 {
					old = true
				}
				if p.Action == "read" && p.Auth == "replacement" && p.HTTP == 200 {
					new = true
				}
			}
			if !old || !new {
				return f.err("rotation_credentials")
			}
		}
		if id == Restore {
			var before, after string
			for _, e := range events {
				if n := e.Native; n != nil {
					if n.Operation == NativePrepare {
						before = n.Volume
					}
					if n.Operation == NativeCommit {
						after = n.Volume
						if !digest.MatchString(n.Data) {
							return f.err("restore_integrity")
						}
					}
				}
			}
			if !digest.MatchString(before) || !digest.MatchString(after) || before == after {
				return f.err("distinct_volume")
			}
		}
		if id == DiskPressure {
			return f.disk()
		}
		if id == Reboot {
			return f.marker("a")
		}
	case IngressLoss:
		return f.ingress()
	default:
		return f.err("unsupported_case")
	}
	return nil
}

func (f caseFacts) baseline() error {
	projects := map[string]bool{}
	ids := map[string]bool{}
	for p := 0; p < 4; p++ {
		var project string
		for a := 0; a < 3; a++ {
			name := fmt.Sprintf("%s-p%da%d", f.g.RunID, p, a)
			var observed *AppProof
			for _, v := range f.apps(name, "read", 200) {
				x := v.App
				if x.Observed == x.Generation && x.State == "running" && x.ObservedImage == imageDigest(f.g.FixtureA) && f.runtime(name, x.ID, x.Generation, "a") {
					observed = x
				}
			}
			if observed == nil || ids[observed.ID] {
				return f.err("baseline_runtime")
			}
			ids[observed.ID] = true
			if project != "" && project != observed.Project {
				return f.err("baseline_project")
			}
			project = observed.Project
		}
		if projects[project] {
			return f.err("baseline_project")
		}
		projects[project] = true
	}
	if len(f.labs(LabResources, "")) == 0 {
		return f.err("baseline_resources")
	}
	return nil
}

func (f caseFacts) concurrency() error {
	name := f.g.RunID + "-h2"
	creates := f.apps(name, "create", 201)
	if len(creates) != 2 || creates[0].App.ID == creates[1].App.ID || creates[0].App.Generation != 1 || creates[1].App.Generation != 1 {
		return f.err("incarnation")
	}
	id := creates[0].App.ID
	fresh := creates[1].App.ID
	accepted, rejected := 0, 0
	recreated, staleRejected, freshPreserved := false, false, false
	for _, p := range f.apps(name, "", 0) {
		if p.Action == "create" && p.App != nil && p.App.ID == fresh {
			recreated = true
		}
		if p.IfMatch == (TagProof{id, 1}) && (p.Action == "scale" || p.Action == "update") {
			if p.HTTP == 202 {
				accepted++
				if p.OperationGeneration != 2 {
					return f.err("cas_generation")
				}
			}
			if p.HTTP == 412 {
				rejected++
				if recreated {
					staleRejected = true
				}
			}
		}
		if staleRejected && p.Action == "read" && p.App != nil && p.App.ID == fresh && p.App.Generation == 1 && p.ETag == (TagProof{fresh, 1}) {
			freshPreserved = true
		}
	}
	if accepted != 1 || rejected != 3 || !freshPreserved || !f.finalized(name, id) || !f.finalized(name, fresh) {
		return f.err("cas_and_finalization")
	}
	old := f.labs(LabForeignCreate, f.g.RunID+"-foreign")
	preserved := f.labs(LabForeignInspect, f.g.RunID+"-foreign")
	removed := f.labs(LabForeignRemove, f.g.RunID+"-foreign")
	if len(old) != 1 || len(preserved) != 1 || len(removed) != 1 || !digest.MatchString(old[0].Observation.Service) || old[0].Observation.Service != preserved[0].Observation.Service || old[0].Observation.Spec != preserved[0].Observation.Spec || !removed[0].Observation.Absent {
		return f.err("foreign_ownership")
	}
	return nil
}

func (f caseFacts) deployments() error {
	name := f.g.RunID + "-marker"
	acks := f.apps(name, "deploy", 202)
	roll := f.apps(name, "rollback", 202)
	if len(acks) != 3 || len(roll) != 1 || acks[0].Image != imageDigest(f.g.FixtureA) || acks[1].Image != imageDigest(f.g.FixtureB) || acks[1].Key != acks[2].Key || acks[1].Request != acks[2].Request || acks[1].IfMatch != acks[2].IfMatch || !sameJSON(acks[1].Ack, acks[2].Ack) || acks[0].Ack.ID == acks[1].Ack.ID || roll[0].Target != acks[0].Ack.ID || roll[0].Ack.Generation != acks[1].Ack.Generation+1 {
		return f.err("deployment_replay")
	}
	conflict := f.apps(name, "deploy", 409)
	if len(conflict) != 1 || conflict[0].Key != acks[1].Key || conflict[0].Request == acks[1].Request {
		return f.err("conflicting_command")
	}
	ids := map[string]bool{acks[0].Ack.ID: true, acks[1].Ack.ID: true, roll[0].Ack.ID: true}
	history := false
	for _, h := range f.apps(name, "history", 200) {
		if h.HistoryCount != 3 {
			continue
		}
		seen := map[string]bool{}
		for _, d := range h.History {
			if !ids[d.ID] || seen[d.ID] {
				return f.err("deployment_history")
			}
			seen[d.ID] = true
		}
		history = len(seen) == 3
	}
	if !history {
		return f.err("deployment_history")
	}
	for _, ack := range []*APIProof{acks[0], acks[1], roll[0]} {
		expected := ack.Image
		if ack.Action == "rollback" {
			expected = imageDigest(f.g.FixtureA)
		}
		success := false
		for _, p := range f.apps(name, "deployment", 200) {
			d := p.Deployment
			if d.ID == ack.Ack.ID && (d.Status == "succeeded" || d.Status == "success") && d.Generation == ack.Ack.Generation && d.Resolved == expected && d.Image == expected && (ack.Action != "rollback" || d.Rollback == ack.Target) {
				success = true
			}
		}
		if !success {
			return f.err("deployment_convergence")
		}
	}
	a, b, r := f.live("deploy_a"), f.live("deploy_b"), f.live("rollback")
	if a == nil || b == nil || r == nil || a.Lab == nil || b.Lab == nil || r.Lab == nil || a.Lab.Observation.Task == b.Lab.Observation.Task || b.Lab.Observation.Task == r.Lab.Observation.Task {
		return f.err("task_replacement")
	}
	if e := f.marker("b"); e != nil {
		return e
	}
	return f.marker("a")
}

func (f caseFacts) streams(shutdown bool) error {
	active := map[string]SSEProof{}
	ended := map[string]string{}
	admittedApp := map[string]string{}
	closed := map[string]bool{}
	appLimit, globalLimit, slowLimit := false, false, false
	appReuse, globalReuse, slowReuse := false, false, false
	var appPressure, globalSpare, slowApp string
	var appClosedAt, globalClosedAt, slowClosedAt int64
	var freed int64
	var shutdownAt int64 = -1
	var signalUTC, replacementUTC time.Time
	if shutdown {
		for _, e := range f.events {
			if e.Type == "fault_intent" {
				shutdownAt = e.ElapsedNS
				break
			}
		}
		stops := f.labs(LabControlTerm, "")
		if shutdownAt < 0 || len(stops) != 1 || !stops[0].Observation.ControlStopped || !stops[0].Observation.ControlExitKnown || stops[0].Observation.ControlExitCode != 0 {
			return f.err("shutdown_signal")
		}
		var e error
		signalUTC, e = time.Parse(time.RFC3339Nano, stops[0].Observation.ControlSignalUTC)
		if e != nil {
			return f.err("shutdown_signal_time")
		}
		stopped, e := time.Parse(time.RFC3339Nano, stops[0].Observation.ControlStoppedUTC)
		if e != nil || stopped.Before(signalUTC) {
			return f.err("shutdown_signal_time")
		}
		for _, p := range f.labs(LabIdentity, "") {
			if p.Observation.ControlProcess != stops[0].Observation.ControlProcess {
				at, e := time.Parse(time.RFC3339Nano, p.Observation.ObservedUTC)
				if e != nil || at.Before(stopped) {
					return f.err("shutdown_replacement_time")
				}
				if replacementUTC.IsZero() || at.Before(replacementUTC) {
					replacementUTC = at
				}
			}
		}
		if replacementUTC.IsZero() {
			return f.err("shutdown_replacement_time")
		}
	}
	for _, e := range f.events {
		p := e.SSE
		if p == nil {
			continue
		}
		if !validSSEProof(*p) {
			return f.err("sse_observation")
		}
		switch p.Stage {
		case "admitted":
			if shutdown && e.ElapsedNS >= shutdownAt {
				return f.err("shutdown_admission")
			}
			if _, ok := active[p.Stream]; ok || closed[p.Stream] {
				return f.err("sse_identity")
			}
			within := func(at int64) bool { return at > 0 && e.ElapsedNS >= at && e.ElapsedNS-at <= int64(30*time.Second) }
			if !appReuse && p.App == appPressure && within(appClosedAt) {
				appReuse = true
			}
			if !globalReuse && p.App == globalSpare && within(globalClosedAt) {
				globalReuse = true
			}
			if !slowReuse && p.App == slowApp && within(slowClosedAt) {
				slowReuse = true
			}
			active[p.Stream] = *p
			admittedApp[p.Stream] = p.App
		case "rejected":
			n := 0
			slow := false
			held := 0
			for id, v := range active {
				if ended[id] == "eof" {
					continue // the server ended it, so it holds no slot
				}
				held++
				if v.App == p.App {
					n++
					slow = slow || v.Reason == "slow"
				}
			}
			if n == f.g.SSEPerApp {
				appLimit = true
				if !appReuse {
					appPressure = p.App
				}
				if slow {
					slowLimit = true
					slowApp = p.App
				}
			} else if held == f.g.SSEGlobal && n < f.g.SSEPerApp {
				globalLimit = true
				globalSpare = p.App
			} else if freed > 0 && e.ElapsedNS-freed <= int64(30*time.Second) {
				// The actual server may release a cancelled slot asynchronously.
				// Keep the 429 observation; it proves no reuse until a real 200.
			} else {
				return f.err("sse_unexpected_rejection")
			}
		case "end":
			if admittedApp[p.Stream] != p.App || ended[p.Stream] != "" {
				return f.err("sse_terminal_identity")
			}
			if p.Reason == "malformed" || p.Reason == "read_error" || p.Reason == "remote_truncated" && !shutdown {
				return f.err("sse_frames")
			}
			if shutdown && (e.ElapsedNS < shutdownAt || e.ElapsedNS-shutdownAt > int64(120*time.Second) || closed[p.Stream]) {
				return f.err("shutdown_stream_drain")
			}
			if shutdown {
				endedUTC, err := time.Parse(time.RFC3339Nano, p.UTC)
				if err != nil || endedUTC.Before(signalUTC) || endedUTC.After(replacementUTC) {
					return f.err("shutdown_stream_interval")
				}
			}
			ended[p.Stream] = p.Reason
		case "closed":
			stream, ok := active[p.Stream]
			if !ok || stream.App != p.App {
				return f.err("sse_close")
			}
			held := ended[p.Stream] != "eof"
			if held && !appReuse && p.App == appPressure {
				appClosedAt = e.ElapsedNS
			}
			if held && !globalReuse && globalLimit && globalClosedAt == 0 {
				globalClosedAt = e.ElapsedNS
			}
			if held && stream.Reason == "slow" && p.App == slowApp {
				slowClosedAt = e.ElapsedNS
			}
			delete(active, p.Stream)
			closed[p.Stream] = true
			freed = e.ElapsedNS
		}
	}
	if shutdown {
		if len(active) != 0 || len(closed) != 2 {
			return f.err("shutdown_streams")
		}
		for id := range closed {
			if ended[id] != "eof" && ended[id] != "remote_truncated" {
				return f.err("shutdown_stream_drain")
			}
		}
		return nil
	}
	if len(active) != 0 || !appLimit || !globalLimit || !slowLimit || !appReuse || !globalReuse || !slowReuse {
		return f.err("sse_limit_reuse")
	}
	return nil
}

func (f caseFacts) control(action LabAction) error {
	stops := f.labs(action, "")
	if len(stops) != 1 || !stops[0].Observation.ControlStopped {
		return f.err("control_signal")
	}
	old := stops[0].Observation
	if action == LabControlTerm && (!old.ControlExitKnown || old.ControlExitCode != 0) {
		return f.err("graceful_exit")
	}
	for _, p := range f.labs(LabIdentity, "") {
		o := p.Observation
		if o.ControlProcess != old.ControlProcess && o.ControlTask != old.ControlTask && o.ControlContainer != old.ControlContainer && o.Boot == old.Boot {
			return nil
		}
	}
	return f.err("new_control_process")
}

func (f caseFacts) observer() error {
	cut, healthy, recovered := false, map[ProbeID]bool{}, false
	for _, e := range f.events {
		if p := e.Probe; p != nil {
			if p.Origin == "observed" && p.Probe == LiveProbe && p.HTTP == 0 {
				cut = true
			}
			if cut && p.Origin == "direct" && p.Status == Healthy {
				healthy[p.Probe] = true
			}
			if cut && len(healthy) == 3 && p.Origin == "observed" && p.Probe == LiveProbe && p.Status == Healthy {
				recovered = true
			}
		}
	}
	identities := f.labs(LabIdentity, "")
	if !cut || !healthy[LiveProbe] || !healthy[ReadyProbe] || !healthy[VersionProbe] || !recovered || len(identities) < 3 {
		return f.err("observer_independence")
	}
	first := identities[0].Observation
	for _, p := range identities {
		if p.Observation.ControlProcess != first.ControlProcess || p.Observation.Boot != first.Boot {
			return f.err("observer_target_continuity")
		}
	}
	return nil
}

func (f caseFacts) states() error {
	before, after := map[string]*StateReceipt{}, map[string]*StateReceipt{}
	injected, restored := false, false
	var phase *LabObservation
	for _, e := range f.events {
		if n := e.Native; n != nil {
			if n.Operation == NativeInject {
				injected = true
			}
			if n.Observation != nil {
				phase = n.Observation
			}
		}
		if e.Fault != nil && e.Fault.Phase == Restoration && e.Fault.Native != nil && e.Fault.Native.Restored {
			restored = true
			phase = e.Fault.Native.Observation
		}
		p := e.State
		if p == nil {
			continue
		}
		if p.Runtime == nil || p.Runtime.Target == nil || p.Runtime.Target.ID != p.ID || p.Runtime.Target.Name != p.Application || p.Runtime.Target.Generation != p.Generation || p.Observed != p.Generation || p.Runtime.Observation.Generation != p.Generation || p.Runtime.Observation.Image != fixtureConfig(f.g, p.Runtime.Target.Image) {
			return f.err("snapshot_runtime")
		}
		if phase == nil || p.Runtime.Observation.ControlProcess != phase.ControlProcess || p.Runtime.Observation.ControlTask != phase.ControlTask || p.Runtime.Observation.ControlContainer != phase.ControlContainer || p.Runtime.Observation.Boot != phase.Boot || p.Runtime.Observation.Configuration != phase.Configuration {
			return f.err("snapshot_phase_identity")
		}
		m := before
		if p.Stage == "after" {
			if !injected || !restored {
				return f.err("snapshot_after_recovery")
			}
			m = after
		} else if p.Stage != "before" {
			return f.err("snapshot_stage")
		} else if injected || restored {
			return f.err("snapshot_before_injection")
		}
		if m[p.Application] != nil {
			return f.err("duplicate_snapshot")
		}
		m[p.Application] = p
	}
	if len(before) != 13 || len(after) != 13 {
		return f.err("snapshot_coverage")
	}
	for name, x := range before {
		y := after[name]
		if y == nil || x.ID != y.ID || x.Project != y.Project || x.Generation != y.Generation || x.Replicas != y.Replicas || x.Image != y.Image || x.Intent != y.Intent || x.History != y.History || x.Runtime.Observation.Spec != y.Runtime.Observation.Spec {
			return f.err("preserved_state")
		}
	}
	return nil
}

func (f caseFacts) socket() error {
	// Recompute the controller windows from the signed command/observation
	// transcript, not from a hook's claimed check or a blanket fault interval.
	metrics := newCampaignMetrics(ControllerFullRehearsal, false)
	metrics.started = true
	for _, e := range f.events {
		metrics.observe(e)
	}
	if metrics.invalid || len(metrics.maintenance) != 3 {
		return f.err("socket_maintenance")
	}
	for _, w := range metrics.maintenance {
		if !w.closed || !w.command || (w.ref.Phase != intentFreeze && !w.observed) {
			return f.err("socket_maintenance")
		}
	}
	var baseline, impaired, recovered, direct *LabObservation
	var committed *LabObservation
	restored := false
	injected, reversed := false, false
	originalSpec := ""
	live, ready := 0, 0
	for _, e := range f.events {
		if n := e.Native; n != nil && n.Operation == NativeObserve && n.Observation != nil && !n.Injected {
			if n.Stage != "configured" || n.CurrentSpec == n.OriginalSpec || n.Observation.Mount != hashLab([]byte(filepath.Join(f.g.StateDir, "docker-relay.sock"))) {
				return f.err("socket_relay_mount")
			}
			baseline = n.Observation
		}
		if n := e.Native; n != nil {
			if n.Operation == NativeCommit {
				committed = n.Observation
			}
			if n.Operation == NativePrepare {
				originalSpec = n.OriginalSpec
			}
			if n.Operation == NativeInject {
				injected = true
			}
			if n.Operation == NativeReverse {
				reversed = true
			}
			if injected && !reversed && n.Observation != nil && baseline != nil && n.Observation.ControlProcess != baseline.ControlProcess {
				return f.err("same_process_socket")
			}
			if restored && !reversed && n.Operation == NativeObserve && n.Restored {
				recovered = n.Observation
			}
			if reversed && n.Operation == NativeObserve && n.Restored && n.CurrentSpec == originalSpec {
				direct = n.Observation
			}
		}
		if e.Fault != nil && e.Fault.Phase == Impairment && e.Fault.Native != nil {
			impaired = e.Fault.Native.Observation
		}
		if n := e.Native; n != nil && n.Operation == NativeResume && n.Restored {
			restored = true
		}
		if p := e.Probe; p != nil && injected && !restored {
			if p.Probe == LiveProbe && p.Status == Healthy {
				live++
			}
			if p.Probe == ReadyProbe && p.HTTP == 503 && p.Reason == "docker_unavailable" {
				ready++
			}
		}
	}
	if baseline == nil || impaired == nil || recovered == nil || direct == nil || committed == nil || !sameControl(*committed, *direct) || committed.Mount != direct.Mount || baseline.ControlProcess != impaired.ControlProcess || baseline.ControlProcess != recovered.ControlProcess || direct.ControlProcess == baseline.ControlProcess || direct.Mount != hashLab([]byte("/var/run/docker.sock")) || live < 3 || ready < 3 {
		return f.err("same_process_socket")
	}
	name := f.g.RunID + "-socket"
	acks := f.apps(name, "scale", 202)
	if len(acks) != 1 || acks[0].Request != hashLab([]byte(`{"replicas":2}`)) || !f.runtime(name, acks[0].IfMatch.ID, acks[0].OperationGeneration, "a") {
		return f.err("socket_durable_intent")
	}
	actualEffect := false
	for _, r := range f.labs(LabApplication, name) {
		if r.Target != nil && r.Target.ID == acks[0].IfMatch.ID && r.Target.Generation == acks[0].OperationGeneration && r.Target.Replicas == 2 && r.Observation.Running == 2 && r.Observation.ControlProcess == baseline.ControlProcess {
			actualEffect = true
		}
	}
	if !actualEffect {
		return f.err("socket_runtime_effect")
	}
	return nil
}

func (f caseFacts) ingress() error {
	cut, good, directGood, returned := false, false, false, false
	for _, e := range f.events {
		if e.Fault != nil && e.Fault.Phase == Injection {
			cut = true
		}
		if p := e.Probe; p != nil && cut {
			if p.Probe == directCanary && p.Status == Healthy {
				directGood = true
			}
			if p.Probe == ingressCanary && p.Status == Unavailable {
				good = true
			}
			if good && p.Probe == ingressCanary && p.Status == Healthy {
				returned = true
			}
		}
	}
	if !good || !directGood || !returned {
		return f.err("ingress_isolation_recovery")
	}
	return nil
}

func (f caseFacts) disk() error {
	name := f.g.RunID + "-disk"
	failed := false
	var last *AppProof
	preserved := false
	for _, p := range f.apps(name, "", 0) {
		if p.Action == "update" && (p.HTTP == 500 || p.HTTP == 503) {
			failed = true
		}
		if p.App != nil {
			if !failed {
				last = p.App
			} else if last != nil && p.App.ID == last.ID && p.App.Generation == last.Generation {
				preserved = true
			}
		}
	}
	if !failed || !preserved || last == nil || !f.runtime(name, last.ID, last.Generation, "a") {
		return f.err("disk_last_acknowledgement")
	}
	return f.diskPayload(name, last)
}

// diskPayload proves the content of the last acknowledged state, whose values
// the API redacts. After an accepted write the signed runtime environment must be
// the one that this exact request sent. Otherwise the state is still the created
// one, and its signed specification must be the same before and after the fault.
func (f caseFacts) diskPayload(name string, last *AppProof) error {
	failed, restored, accepted := false, false, ""
	seen := map[string]bool{}
	before, after := map[string]bool{}, map[string]bool{}
	environments := map[string]bool{}
	for _, e := range f.events {
		restored = restored || e.Fault != nil && e.Fault.Phase == Restoration
		if p := e.API; p != nil && p.Name == name && p.Action == "update" {
			if p.HTTP == 202 && !failed {
				accepted = p.Request
			}
			failed = failed || p.HTTP == 500 || p.HTTP == 503
		}
		receipts := []*LabReceipt{e.Lab}
		if e.Live != nil {
			receipts = append(receipts, e.Live.Lab)
		}
		for _, r := range receipts {
			if r == nil || r.Action != LabApplication || r.Target == nil || r.Target.Name != name || r.Target.ID != last.ID || r.Target.Generation != last.Generation || r.Observation.Spec == "" || seen[r.Signature] {
				continue
			}
			seen[r.Signature] = true // a repeated receipt is not a new observation
			if failed && restored {
				after[r.Observation.Spec] = true
				environments[r.Observation.Environment] = true
			} else {
				before[r.Observation.Spec] = true
			}
		}
	}
	if len(after) != 1 {
		return f.err("disk_acknowledged_payload")
	}
	for spec := range before {
		if !after[spec] {
			return f.err("disk_acknowledged_payload")
		}
	}
	if accepted == "" {
		if len(before) != 1 {
			return f.err("disk_acknowledged_payload")
		}
		return nil
	}
	for n := 1; n <= pressureWrites; n++ {
		if hashLab(pressurePayload(f.g.RunID, n)) == accepted {
			if len(environments) == 1 && environments[pressureEnvironment(f.g.RunID, n)] {
				return nil
			}
			break
		}
	}
	return f.err("disk_acknowledged_payload")
}

func (f caseFacts) replay() error {
	var result *ReplayResult
	for _, e := range f.events {
		if e.Replay != nil {
			if result != nil {
				return f.err("duplicate_replay")
			}
			result = e.Replay
		}
	}
	if result == nil || result.End != "completed" || result.FixtureName != f.g.RunID+"-replay" || result.GenerationBefore != 1 || result.GenerationAfter != 2 || result.HistoryCount != 1 || len(result.Receipts) != 3 {
		return f.err("lost_response")
	}
	for i, p := range result.Receipts {
		if p.Check != []CheckID{UpstreamAccepted, ClientLostResponse, ReplaySingleEffect}[i] || p.Verdict != Pass {
			return f.err("lost_response_receipt")
		}
	}
	if result.Receipts[0].UpstreamHTTP != 202 || !result.Receipts[1].ClientEOF || result.Receipts[1].DownstreamBytes != 0 {
		return f.err("actual_client_loss")
	}
	acks := f.apps(result.FixtureName, "deploy", 202)
	if len(acks) != 2 || !sameJSON(acks[0].Ack, acks[1].Ack) || acks[0].Key != acks[1].Key || acks[0].IfMatch != acks[1].IfMatch || acks[0].Request != acks[1].Request || acks[0].Ack.ID != result.DeploymentID {
		return f.err("replay_identity")
	}
	found := false
	for _, h := range f.apps(result.FixtureName, "history", 200) {
		if h.HistoryCount == 1 && h.History[0].ID == result.DeploymentID && h.History[0].Generation == 2 && (h.History[0].Status == "succeeded" || h.History[0].Status == "success") {
			found = true
		}
	}
	if !found || !f.runtime(result.FixtureName, result.AppID, 2, "a") || !f.finalized(result.FixtureName, result.AppID) {
		return f.err("replay_single_durable_effect")
	}
	return nil
}

func (f caseFacts) registry() error {
	name := f.g.RunID + "-registry"
	acks := f.apps(name, "deploy", 202)
	if len(acks) != 3 || !sameJSON(acks[0].Ack, acks[1].Ack) || acks[0].Key != acks[1].Key || acks[0].IfMatch != acks[1].IfMatch || acks[0].Request != acks[1].Request || acks[0].Ack.ID == acks[2].Ack.ID || acks[2].IfMatch.ID != acks[0].IfMatch.ID || acks[2].Ack.Generation != acks[0].Ack.Generation+1 || acks[0].Key == acks[2].Key {
		return f.err("registry_command_identity")
	}
	for _, p := range acks {
		if p.Image != imageDigest(f.g.Faults.UncachedImage) {
			return f.err("registry_image")
		}
	}
	old := acks[0].Ack.ID
	terminal := ""
	restored, replayed, fresh, historyOne, historyTwo := false, false, false, false, false
	success := false
	terminalAfterReplay, terminalAfterSuccess, runtimeAfterSuccess := false, false, false
	var beforeRuntime, afterRuntime *LabObservation
	for _, e := range f.events {
		if e.Fault != nil && e.Fault.Phase == Restoration {
			if terminal == "" {
				return f.err("terminal_before_restore")
			}
			restored = true
		}
		if r := e.Lab; r != nil && r.Action == LabRuntimeSnapshot {
			if !restored || fresh || r.Target == nil || r.Target.Name != name || r.Target.ID != acks[0].IfMatch.ID || r.Target.Generation != acks[0].Ack.Generation || r.Target.Replicas != 1 || r.Target.Image != "c" || r.Reason != "ok" || !validRuntimeSnapshot(r.Observation) || (!r.Observation.Absent && (r.Observation.Generation > r.Target.Generation || (r.Observation.Image != f.g.FixtureConfigA && r.Observation.Image != f.g.FixtureConfigB && r.Observation.Image != f.g.Faults.UncachedConfig))) {
				return f.err("registry_replay_runtime")
			}
			if !replayed {
				if beforeRuntime != nil {
					return f.err("registry_replay_runtime")
				}
				o := r.Observation
				beforeRuntime = &o
			} else {
				if beforeRuntime == nil || afterRuntime != nil || !sameRuntimeSnapshot(*beforeRuntime, r.Observation) {
					return f.err("registry_replay_runtime")
				}
				o := r.Observation
				afterRuntime = &o
			}
		}
		if r := e.Lab; r != nil && r.Action == LabApplication && r.Target != nil && r.Target.Name == name && r.Target.ID == acks[2].IfMatch.ID && r.Target.Generation == acks[2].Ack.Generation && r.Target.Image == "c" {
			if !fresh || !success {
				return f.err("registry_runtime_before_fresh_success")
			}
			o := r.Observation
			if o.Generation != acks[2].Ack.Generation || o.Image != f.g.Faults.UncachedConfig || o.Desired != 1 || o.Running != 1 || !digest.MatchString(o.Task) || !digest.MatchString(o.Service) || !digest.MatchString(o.Spec) {
				return f.err("registry_recovery_runtime")
			}
			runtimeAfterSuccess = true
		}
		p := e.API
		if p == nil || p.Name != name {
			continue
		}
		if p.Ack != nil && p.Ack.ID == old && restored {
			replayed = true
		}
		if p.Ack != nil && p.Ack.ID == acks[2].Ack.ID {
			if !replayed || !historyOne || !terminalAfterReplay || afterRuntime == nil {
				return f.err("fresh_after_replay")
			}
			fresh = true
		}
		if d := p.Deployment; d != nil {
			if d.ID == old {
				if d.Status == "failed" {
					if terminal == "" {
						if restored {
							return f.err("terminal_after_restore")
						}
						terminal = d.Record
					} else if terminal != d.Record {
						return f.err("terminal_record_changed")
					}
					if replayed && !fresh {
						terminalAfterReplay = true
					}
					if fresh && success {
						terminalAfterSuccess = true
					}
				} else if terminal != "" {
					return f.err("terminal_resurrection")
				}
			}
			if d.ID == acks[2].Ack.ID && (d.Status == "succeeded" || d.Status == "success") {
				if !fresh || d.Generation != acks[2].Ack.Generation || d.Image != imageDigest(f.g.Faults.UncachedImage) || d.Resolved != imageDigest(f.g.Faults.UncachedImage) {
					return f.err("registry_success_before_fresh")
				}
				success = true
			}
		}
		if p.Action == "history" && p.HTTP == 200 {
			if replayed && !fresh && terminalAfterReplay && afterRuntime != nil && p.HistoryCount == 1 && p.History[0].ID == old {
				historyOne = true
			}
			if fresh && p.HistoryCount == 2 {
				ids := map[string]bool{}
				for _, d := range p.History {
					ids[d.ID] = true
				}
				historyTwo = ids[old] && ids[acks[2].Ack.ID]
			}
		}
	}
	if !restored || !replayed || !fresh || !success || !terminalAfterReplay || !terminalAfterSuccess || !runtimeAfterSuccess || !historyOne || !historyTwo || beforeRuntime == nil || afterRuntime == nil || !f.runtime(name, acks[2].IfMatch.ID, acks[2].Ack.Generation, "c") {
		return f.err("registry_explicit_recovery")
	}
	return nil
}

func (f caseFacts) native() error {
	var prepared *NativeReceipt
	injected, impaired, restored, committed, released := false, false, false, false, false
	arm := false
	for _, e := range f.events {
		if n := e.Native; n != nil {
			if n.Scenario != f.id || n.Run != f.g.RunID || n.Scope != nativeScope(f.g) || n.Reason != "ok" {
				return f.err("native_scope")
			}
			if n.Operation == NativePrepare {
				if prepared != nil || n.Stage != "prepared" || !digest.MatchString(n.Lease) {
					return f.err("native_prepare")
				}
				prepared = n
			}
			if prepared == nil || n.Lease != prepared.Lease || n.OriginalSpec != prepared.OriginalSpec || n.OriginalBoot != prepared.OriginalBoot {
				return f.err("native_lease")
			}
			if n.Operation == NativeInject {
				if !arm || injected || !n.Injected {
					return f.err("native_injection")
				}
				injected = true
			}
			if n.Impaired && injected {
				impaired = true
			}
			if n.Restored && injected {
				restored = true
			}
			if n.Operation == NativeCommit {
				if !restored || !impaired || n.Stage != "committed" {
					return f.err("native_commit")
				}
				committed = true
			}
			if n.Observation != nil {
				if n.Observation.Source != f.g.Source || n.Observation.ControlImage != f.g.CandidateConfig || n.Observation.CandidateManifest != imageDigest(f.g.CandidateReference) {
					return f.err("candidate_runtime_identity")
				}
				if (f.id == RegistryFailure || f.id == IngressLoss || f.id == DiskPressure) && prepared.Observation != nil && n.Observation.ControlProcess != prepared.Observation.ControlProcess {
					return f.err("unexpected_control_restart")
				}
			}
			if f.id == RegistryFailure && injected && !restored && !n.Uncached {
				return f.err("uncached_registry")
			}
			if f.id == DiskPressure && n.Operation == NativeInject && !n.WriteFailed {
				return f.err("actual_enospc")
			}
			if f.id == DiskPressure && n.Operation == NativeCommit && (n.Database == nil || n.Database.Integrity != "ok" || n.Database.ForeignKeys != 0 || n.Database.Schema != f.g.Faults.SchemaVersion) {
				return f.err("disk_database_integrity")
			}
			if f.id == Reboot && n.Operation == NativeCommit && (n.CurrentBoot == n.OriginalBoot || !digest.MatchString(n.CurrentBoot)) {
				return f.err("actual_reboot")
			}
		}
		if w := e.Witness; w != nil {
			if prepared == nil {
				return f.err("watchdog_before_prepare")
			}
			req := WitnessRequest{Schema: WitnessVersion, Run: f.g.RunID, Nonce: w.Nonce, Operation: w.Operation, Scenario: f.id, Lease: prepared.Lease, Previous: w.Previous}
			bytes, _ := json.Marshal(req)
			if w.Request != hashLab(bytes) {
				return f.err("watchdog_request_binding")
			}
			switch w.Operation {
			case WitnessArmFault:
				if arm || injected || w.Arm == nil || w.Arm.Lease != prepared.Lease || w.Arm.Scenario != f.id {
					return f.err("watchdog_arm")
				}
				arm = true
			case WitnessRelease:
				if !committed || released {
					return f.err("watchdog_release")
				}
				released = true
			default:
				return f.err("watchdog_operation")
			}
		}
	}
	if prepared == nil || !injected || !impaired || !restored || !committed || !released {
		return f.err("native_coverage")
	}
	return nil
}

// Static registration is explicit; adding a scenario to the scheduler without
// its independent oracle refuses preflight rather than silently trusting a hook.
func missingSemanticOracles() []ScenarioID {
	out := []ScenarioID{}
	for _, a := range CampaignSchedule() {
		switch a.Scenario {
		case BindData, BaselineEarly, BaselineLate, Concurrency, SSE, SocketLoss, EngineRestart, RegistryFailure, ObserverPath, IngressLoss, LostResponse, Crash, Shutdown, DiskPressure, Restore, Rotation, Reboot:
		default:
			out = append(out, a.Scenario)
		}
	}
	return out
}
