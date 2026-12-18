package genesis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

type campaignNativeCase struct {
	b         *campaignRuntime
	id        ScenarioID
	lease     string
	arm       *WitnessArm
	emit      func(CampaignEvent) error
	committed bool
	recovered bool
}

func (b *campaignRuntime) beginNative(ctx context.Context, id ScenarioID, emit func(CampaignEvent) error) (*campaignNativeCase, error) {
	if b.native == nil || b.witness == nil || b.o.Campaign.Guard.Faults == nil {
		return nil, liveInvalid("scope")
	}
	r, e := b.native.call(ctx, NativePrepare, id, "", nil)
	if e != nil {
		return nil, liveInvalid("collector")
	}
	if r.Stage != "prepared" || r.Lease == "" || emit(CampaignEvent{Type: "native", Scenario: id, Native: &r}) != nil {
		return nil, liveInvalid("collector")
	}
	w, e := b.witness.call(ctx, WitnessRequest{Operation: WitnessArmFault, Scenario: id, Lease: r.Lease})
	if e != nil || w.Arm == nil || !w.Arm.valid(b.o.Campaign.Guard, id, r.Lease, time.Now()) || emit(CampaignEvent{Type: "witness", Scenario: id, Witness: &w}) != nil {
		return nil, liveInvalid("collector")
	}
	return &campaignNativeCase{b: b, id: id, lease: r.Lease, arm: w.Arm, emit: emit}, nil
}
func (c *campaignNativeCase) call(ctx context.Context, op NativeOperation) (NativeReceipt, error) {
	var arm *WitnessArm
	if op == NativeConfigure || op == NativeInject {
		arm = c.arm
	}
	var dispatch func(NativeRequest) error
	dispatchAt := int64(0)
	if c.id == SocketLoss && (op == NativeConfigure || op == NativeReverse || op == NativeInject) {
		dispatch = func(req NativeRequest) error {
			if err := c.emit(CampaignEvent{Type: "native_dispatch", Scenario: c.id, Dispatch: &NativeDispatch{req.Operation, req.Lease, req.Nonce}}); err != nil {
				return err
			}
			if !c.b.campaignStart.IsZero() {
				dispatchAt = int64(time.Since(c.b.campaignStart))
			}
			return nil
		}
	}
	r, e := c.b.native.callObserved(ctx, op, c.id, c.lease, arm, dispatch)
	if e != nil {
		return r, liveInvalid("collector")
	}
	if c.emit(CampaignEvent{Type: "native", Scenario: c.id, Native: &r, NativeCapturedNS: dispatchAt}) != nil {
		return r, liveInvalid("collector")
	}
	return r, nil
}
func (c *campaignNativeCase) phase(kind Kind, r NativeReceipt) error {
	return c.emit(CampaignEvent{Type: "fault", Scenario: c.id, Fault: &CampaignFault{Phase: kind, Native: &r}})
}
func (c *campaignNativeCase) poll(ctx context.Context, budget time.Duration, test func(NativeReceipt) (bool, error)) (NativeReceipt, error) {
	var last NativeReceipt
	e := c.b.live.wait(ctx, budget, func(ctx context.Context) (bool, error) {
		ctx = withObservationCapture(ctx, ScenarioLane, c.b.annotateTurnoverRow)
		r, e := c.b.native.call(ctx, NativeObserve, c.id, c.lease, nil)
		captured := capturedObservation(ctx, ControllerRow{}).MaintenanceCapturedNS
		if e != nil {
			if r.Reason == "owner_mismatch" || r.Reason == "engine_mismatch" {
				return false, liveFail("runtime_identity")
			}
			if r.Schema != "" && !r.verify(c.b.o.Campaign.Guard.Faults.AgentPublic) {
				return false, liveInvalid("collector")
			}
			return false, nil
		}
		ok, e := test(r)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if ok {
			last = r
			// The reader closes turnover at the verified body's completion,
			// not at later decoding, signature verification or evidence I/O.
			stamp := int64(0)
			if c.id == SocketLoss {
				stamp = captured
			}
			if c.emit(CampaignEvent{Type: "native", Scenario: c.id, Native: &r, NativeCapturedNS: stamp}) != nil {
				return false, liveInvalid("collector")
			}
		}
		return ok, e
	})
	return last, e
}
func (c *campaignNativeCase) commit(ctx context.Context) error {
	r, e := c.call(ctx, NativeCommit)
	if e != nil || r.Stage != "committed" || !r.Restored {
		return liveInvalid("collector")
	}
	w, e := c.b.witness.call(ctx, WitnessRequest{Operation: WitnessRelease, Scenario: c.id, Lease: c.lease})
	if e != nil || c.emit(CampaignEvent{Type: "witness", Scenario: c.id, Witness: &w}) != nil {
		return liveInvalid("collector")
	}
	c.committed = true
	return c.recoveryVerified()
}
func (c *campaignNativeCase) recoveryVerified() error {
	if c.recovered {
		return nil
	}
	if e := c.emit(CampaignEvent{Type: "recovery_verified", Scenario: c.id}); e != nil {
		return e
	}
	c.recovered = true
	return nil
}
func (c *campaignNativeCase) abort() {
	if c.committed {
		return
	}
	ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
	defer stop()
	if _, e := c.b.native.call(ctx, NativeReverse, c.id, c.lease, nil); e == nil {
		_, _ = c.b.witness.call(ctx, WitnessRequest{Operation: WitnessAbort, Scenario: c.id, Lease: c.lease})
	}
}

func (b *campaignRuntime) pauseIntent(ctx context.Context, c *campaignNativeCase) (func(), error) {
	for {
		if b.scalesConverged(ctx) != nil {
			return nil, liveInvalid("timeout")
		}
		if err := b.lockIntent(ctx); err != nil {
			return nil, err
		}
		if !b.scalesOpen() {
			break
		}
		b.intentGate.Unlock() // accepted just before the lock
	}
	end, err := c.beginMaintenance(ctx, intentFreeze)
	if err != nil {
		b.intentGate.Unlock()
		return nil, err
	}
	for _, a := range b.http.apps {
		a.convergencePaused.Store(true)
	}
	return func() {
		if !c.committed || !c.recovered {
			// The run has failed and its reversal still follows. A mutation that a
			// temporary writer acknowledges now would disappear with that writer,
			// so the lane stays frozen until the run ends.
			return
		}
		for _, a := range b.http.apps {
			a.convergencePaused.Store(false)
		}
		_ = end(func() { b.intentGate.Unlock() })
	}, nil
}
func (b *campaignRuntime) publicHealthy(ctx context.Context) bool {
	for _, p := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
		r, e := b.http.call(ctx, "GET", "/api/v1/"+string(p), nil, "", false)
		if e != nil || validateProbe(p, r.code, "application/json", "", r.body, b.o.Expected) != Healthy {
			return false
		}
	}
	return true
}
func (b *campaignRuntime) adoptNative(r NativeReceipt, changedBoot bool) error {
	if r.Observation == nil {
		return liveInvalid("collector")
	}
	o := *r.Observation
	g := b.o.Campaign.Guard
	before := b.live.control
	if o.Configuration != before.Configuration {
		return liveFail("runtime_identity")
	}
	if o.Platform != g.Platform || o.Engine != before.Engine || o.Source != g.Source || o.ControlImage != g.CandidateConfig || o.CandidateManifest != imageDigest(g.CandidateReference) || o.SSEGlobal != g.SSEGlobal || o.SSEPerApp != g.SSEPerApp || o.ControlProcess == "" || (changedBoot && o.Boot == before.Boot) || (!changedBoot && o.Boot != before.Boot) {
		return liveFail("runtime_identity")
	}
	b.live.control = o
	return nil
}
func (b *campaignRuntime) workloadConverged(ctx context.Context, budget time.Duration) error {
	return b.live.wait(ctx, budget, func(ctx context.Context) (bool, error) {
		for _, owned := range b.http.apps {
			owned.mu.Lock()
			a, _, e := b.http.app(ctx, owned.app.Name)
			if e != nil {
				owned.mu.Unlock()
				return false, nil
			}
			if !owned.matches(a) {
				owned.mu.Unlock()
				return false, liveFail("api_identity")
			}
			if a.DesiredGeneration != a.ObservedGeneration || a.ObservedState != "running" || imageDigest(a.ObservedImage) != imageDigest(b.o.FixtureImage) {
				owned.mu.Unlock()
				return false, nil
			}
			proof, e := b.live.labDo(ctx, LabRequest{Action: LabApplication, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: a.Replicas, Image: "a"})
			if e != nil {
				owned.mu.Unlock()
				return false, e
			}
			owned.changed = time.Time{}
			owned.mu.Unlock()
			if e = b.live.event("runtime", Pass, "ok", 200, a, "", &proof); e != nil {
				return false, e
			}
		}
		return true, nil
	})
}

type nativeAPISnapshot struct {
	app             replayApp
	intent, history string
	runtimeSpec     string
}

// desiredState hashes the complete public desired state at one ETag. The API
// redacts environment values; their keys are part of the hash.
func (b *campaignRuntime) desiredState(ctx context.Context, name, tag string) (string, error) {
	r, e := b.http.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
	if e != nil || r.code != 200 || r.header.Get("ETag") != tag {
		return "", liveInvalid("collector")
	}
	return desiredProof(r.body)
}

func desiredProof(data []byte) (string, error) {
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil {
		return "", liveInvalid("collector")
	}
	desired := map[string]json.RawMessage{}
	for _, k := range []string{"id", "project_id", "name", "image", "desired_generation", "desired_run_state", "replicas", "source_type", "env_vars", "ports", "volumes", "expose", "ingress_container_port"} {
		v, ok := body[k]
		if !ok {
			return "", liveInvalid("collector")
		}
		desired[k] = v
	}
	canonical, _ := json.Marshal(desired)
	return hashLab(canonical), nil
}

func (b *campaignRuntime) snapshots(ctx context.Context, stage string, emit func(CampaignEvent) error) (map[string]nativeAPISnapshot, error) {
	// The minute mutation may have acquired its lock just before this reserved
	// case. Drain its existing acknowledgement before freezing the baseline;
	// accepted-but-not-yet-observed is not an identity failure.
	if stage == "before" {
		if e := b.workloadConverged(ctx, 120*time.Second); e != nil {
			return nil, e
		}
	}
	names := []string{}
	for _, a := range b.http.apps {
		names = append(names, a.app.Name)
	}
	if b.live.marker.ID != "" {
		names = append(names, b.live.marker.Name)
	}
	sort.Strings(names)
	out := map[string]nativeAPISnapshot{}
	for _, name := range names {
		a, tag, e := b.http.app(ctx, name)
		if e != nil {
			return nil, liveInvalid("collector")
		}
		intent, e := b.desiredState(ctx, name, tag)
		if e != nil {
			return nil, e
		}
		history, e := b.live.history(ctx, name)
		if e != nil {
			return nil, e
		}
		h, _ := json.Marshal(history)
		s := nativeAPISnapshot{app: a, intent: intent, history: hashLab(h)}
		var runtime *LabReceipt
		if stage == "before" || stage == "after" {
			var p LabReceipt
			e := b.live.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
				v, err := b.lab.Do(ctx, LabRequest{Action: LabApplication, Application: name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: a.Replicas, Image: fixtureKind(b.o.Campaign.Guard, a.Image)})
				if err != nil && v.Reason == "not_converged" {
					return false, nil
				}
				if err != nil {
					return false, liveLabFailure(v)
				}
				if b.live.checkControl(v) != nil {
					return false, liveFail("runtime_identity")
				}
				p = v
				return true, nil
			})
			if e != nil {
				return nil, e
			}
			runtime = &p
			s.runtimeSpec = p.Observation.Spec
		}
		out[name] = s
		proof := StateReceipt{Stage: stage, Application: name, ID: a.ID, Project: a.ProjectID, Generation: a.DesiredGeneration, Observed: a.ObservedGeneration, Replicas: a.Replicas, Image: imageDigest(a.Image), Intent: s.intent, History: s.history, Runtime: runtime}
		if emit(CampaignEvent{Type: "state", State: &proof}) != nil {
			return nil, liveInvalid("collector")
		}
	}
	return out, nil
}
func sameSnapshots(a, b map[string]nativeAPISnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	for name, x := range a {
		y, ok := b[name]
		if !ok || x.app.ID != y.app.ID || x.app.ProjectID != y.app.ProjectID || x.app.DesiredGeneration != y.app.DesiredGeneration || x.intent != y.intent || x.history != y.history || x.runtimeSpec == "" || x.runtimeSpec != y.runtimeSpec {
			return false
		}
	}
	return true
}

func (b *campaignRuntime) socketLoss(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = RuntimeCase
	a, _, e := b.live.create(ctx, b.o.Campaign.Guard.RunID+"-socket", b.o.FixtureImage, false)
	if e != nil {
		return nil, e
	}
	if _, _, e = b.live.converged(ctx, a, b.o.FixtureImage); e != nil {
		return nil, e
	}
	c, e := b.beginNative(ctx, SocketLoss, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	if emit(CampaignEvent{Type: "fault_intent", Scenario: SocketLoss}) != nil {
		return nil, liveInvalid("collector")
	}
	resume, e := b.pauseIntent(ctx, c)
	if e != nil {
		return nil, e
	}
	defer resume()
	setupCtx, setupStop := context.WithTimeout(ctx, 120*time.Second)
	defer setupStop()
	setupEnd, e := c.beginMaintenance(setupCtx, relaySetup)
	if e != nil {
		return nil, e
	}
	defer c.clearMaintenance(relaySetup)
	if _, e = c.call(setupCtx, NativeConfigure); e != nil {
		return nil, e
	}
	before, e := c.poll(setupCtx, 120*time.Second, func(r NativeReceipt) (bool, error) {
		return r.Observation != nil && replacementControl(b.live.control, *r.Observation), nil
	})
	if e != nil {
		return nil, e
	}
	if e = b.adoptNative(before, false); e != nil {
		return nil, e
	}
	if e = setupEnd(); e != nil {
		return nil, e
	}
	if e = b.live.wait(setupCtx, 120*time.Second, func(ctx context.Context) (bool, error) { return b.publicHealthy(ctx), nil }); e != nil {
		return nil, e
	}
	baseline := b.live.control
	injected, e := c.call(ctx, NativeInject)
	if e != nil {
		return nil, e
	}
	if e = c.phase(Injection, injected); e != nil {
		return nil, e
	}
	impair, e := c.poll(ctx, 30*time.Second, func(r NativeReceipt) (bool, error) {
		if !r.Impaired || r.Observation == nil {
			return false, nil
		}
		if r.Observation.ControlProcess != baseline.ControlProcess {
			return false, liveFail("runtime_identity")
		}
		for i := 0; i < 3; i++ {
			live, e := b.http.call(ctx, "GET", "/api/v1/live", nil, "", false)
			ready, e2 := b.http.call(ctx, "GET", "/api/v1/ready", nil, "", false)
			var reason struct {
				Code string `json:"code"`
			}
			if e != nil || e2 != nil || live.code != 200 || ready.code != 503 || selected(ready.body, &reason) != nil || reason.Code != "docker_unavailable" {
				return false, nil
			}
		}
		return true, nil
	})
	if e != nil {
		return nil, e
	}
	if e = c.phase(Impairment, impair); e != nil {
		return nil, e
	}
	current, tag, e := b.http.app(ctx, a.Name)
	if e != nil {
		return nil, liveInvalid("collector")
	}
	r, e := b.http.call(ctx, "POST", "/api/v1/apps/"+a.Name+"/scale", []byte(`{"replicas":2}`), tag, true)
	var ack struct {
		Generation int64 `json:"generation"`
	}
	if e != nil || r.code != 202 || selected(r.body, &ack) != nil || ack.Generation != current.DesiredGeneration+1 {
		return nil, liveFail("generation")
	}
	a.DesiredGeneration = ack.Generation
	a.Replicas = 2
	restored, e := c.call(ctx, NativeResume)
	if e != nil || !restored.Restored {
		return nil, liveInvalid("collector")
	}
	if e = c.phase(Restoration, restored); e != nil {
		return nil, e
	}
	recovery, stop := context.WithTimeout(ctx, 120*time.Second)
	defer stop()
	if e = b.live.wait(recovery, 120*time.Second, func(ctx context.Context) (bool, error) {
		r, e := b.native.call(ctx, NativeObserve, SocketLoss, c.lease, nil)
		if e != nil || r.Observation == nil {
			return false, nil
		}
		if r.Observation.ControlProcess != baseline.ControlProcess {
			return false, liveFail("runtime_identity")
		}
		if !b.publicHealthy(ctx) {
			return false, nil
		}
		if e := emit(CampaignEvent{Type: "native", Scenario: SocketLoss, Native: &r}); e != nil {
			return false, liveInvalid("collector")
		}
		return true, nil
	}); e != nil {
		return nil, e
	}
	if _, _, e = b.live.converged(recovery, a, b.o.FixtureImage); e != nil {
		return nil, e
	}
	if e = b.workloadConverged(recovery, 120*time.Second); e != nil {
		return nil, e
	}
	if e = c.recoveryVerified(); e != nil {
		return nil, e
	}
	// Same-process recovery is already proved within its original deadline.
	// Restoring the original direct mount is a separately bounded planned
	// turnover, still inside this case's immutable reservation.
	directCtx, directStop := context.WithTimeout(ctx, 120*time.Second)
	defer directStop()
	directEnd, e := c.beginMaintenance(directCtx, directRestore)
	if e != nil {
		return nil, e
	}
	defer c.clearMaintenance(directRestore)
	if _, e = c.call(directCtx, NativeReverse); e != nil {
		return nil, e
	}
	direct, e := c.poll(directCtx, 120*time.Second, func(r NativeReceipt) (bool, error) {
		return r.Restored && r.Observation != nil && replacementControl(baseline, *r.Observation), nil
	})
	if e != nil {
		return nil, e
	}
	if e = b.adoptNative(direct, false); e != nil {
		return nil, e
	}
	if e = directEnd(); e != nil {
		return nil, e
	}
	if e = b.live.wait(directCtx, 120*time.Second, func(ctx context.Context) (bool, error) { return b.publicHealthy(ctx), nil }); e != nil {
		return nil, e
	}
	if e = b.workloadConverged(directCtx, 120*time.Second); e != nil {
		return nil, e
	}
	if e = c.commit(directCtx); e != nil {
		return nil, e
	}
	if e = b.live.delete(ctx, a); e != nil {
		return nil, e
	}
	return []CampaignCaseReceipt{{Scenario: SocketLoss, Check: "same_process_socket_recovery", Verdict: Pass}}, nil
}

func (b *campaignRuntime) engineRestart(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	return b.machineCase(ctx, EngineRestart, emit)
}
func (b *campaignRuntime) reboot(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	return b.machineCase(ctx, Reboot, emit)
}
func (b *campaignRuntime) machineCase(ctx context.Context, id ScenarioID, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	c, e := b.beginNative(ctx, id, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	resume, e := b.pauseIntent(ctx, c)
	if e != nil {
		return nil, e
	}
	defer resume()
	before, e := b.snapshots(ctx, "before", emit)
	if e != nil {
		return nil, e
	}
	// The exclusion window starts here, so the preparation still counts.
	if emit(CampaignEvent{Type: "fault_intent", Scenario: id}) != nil {
		return nil, liveInvalid("collector")
	}
	start := time.Now()
	if id == Reboot {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, start.Add(300*time.Second))
		defer stop()
	}
	injected, e := c.call(ctx, NativeInject)
	if e != nil {
		return nil, e
	}
	if e = c.phase(Injection, injected); e != nil {
		return nil, e
	}
	var impaired NativeReceipt
	if id == Reboot {
		unavailable := false
		e = b.live.wait(ctx, 60*time.Second, func(ctx context.Context) (bool, error) {
			r, e := b.http.call(ctx, "GET", "/api/v1/live", nil, "", false)
			unavailable = e != nil || r.code == 0
			return unavailable, nil
		})
		if e != nil {
			return nil, e
		}
		impaired, e = c.poll(ctx, max(0, 300*time.Second-time.Since(start)), func(r NativeReceipt) (bool, error) {
			return unavailable && r.Impaired && r.CurrentBoot != "" && r.CurrentBoot != r.OriginalBoot, nil
		})
	} else {
		impaired, e = c.poll(ctx, 60*time.Second, func(r NativeReceipt) (bool, error) { return r.Impaired, nil })
	}
	if e != nil {
		return nil, e
	}
	if e = c.phase(Impairment, impaired); e != nil {
		return nil, e
	}
	budget, from := 180*time.Second, time.Now()
	if id == Reboot {
		budget = max(0, 300*time.Second-time.Since(start))
	}
	// The agent refuses until Docker answers. A slow start has the same budget.
	if e = b.live.wait(ctx, budget, func(ctx context.Context) (bool, error) {
		r, e := c.call(ctx, NativeReverse)
		if e != nil && (id != EngineRestart || r.Reason != "transport") {
			return false, e // only the signed refusal of the agent is retried
		}
		return e == nil, nil
	}); e != nil {
		return nil, e
	}
	restored, e := c.poll(ctx, max(0, budget-time.Since(from)), func(r NativeReceipt) (bool, error) { return r.Restored, nil })
	if e != nil {
		return nil, e
	}
	if e = c.phase(Restoration, restored); e != nil {
		return nil, e
	}
	recovery, stop := context.WithTimeout(ctx, budget)
	defer stop()
	ready, e := c.poll(recovery, budget, func(r NativeReceipt) (bool, error) { return r.Observation != nil && b.publicHealthy(ctx), nil })
	if e != nil {
		return nil, e
	}
	if e = b.adoptNative(ready, id == Reboot); e != nil {
		return nil, e
	}
	if e = b.workloadConverged(recovery, budget); e != nil {
		return nil, e
	}
	after, e := b.snapshots(recovery, "after", emit)
	if e != nil {
		return nil, e
	}
	if !sameSnapshots(before, after) {
		return nil, liveFail("generation")
	}
	checks := []CampaignCaseReceipt{{Scenario: id, Check: "engine_state_recovery", Verdict: Pass}}
	if id == Reboot {
		if e = b.live.markerRead(recovery, b.live.marker, "a", "marker_after_reboot", MarkerReboot); e != nil {
			return nil, e
		}
		checks = []CampaignCaseReceipt{{Scenario: Reboot, Check: "guest_reboot_identity_recovery", Verdict: Pass}, {Scenario: Reboot, Check: MarkerReboot, Verdict: Pass}}
	}
	if e = c.commit(recovery); e != nil {
		return nil, e
	}
	return checks, nil
}

func (b *campaignRuntime) ingressLoss(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	c, e := b.beginNative(ctx, IngressLoss, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	if e = b.canary(ctx, false); e != nil {
		return nil, e
	}
	if e = b.canary(ctx, true); e != nil {
		return nil, e
	}
	// The exclusion window starts here, so the preparation still counts.
	if emit(CampaignEvent{Type: "fault_intent", Scenario: IngressLoss}) != nil {
		return nil, liveInvalid("collector")
	}
	r, e := c.call(ctx, NativeInject)
	if e != nil {
		return nil, e
	}
	if e = c.phase(Injection, r); e != nil {
		return nil, e
	}
	bad, e := c.poll(ctx, 60*time.Second, func(r NativeReceipt) (bool, error) {
		if !r.Impaired {
			return false, nil
		}
		if e := b.canary(ctx, false); e != nil {
			return false, e
		}
		return b.canary(ctx, true) != nil, nil
	})
	if e != nil {
		return nil, e
	}
	if e = c.phase(Impairment, bad); e != nil {
		return nil, e
	}
	if _, e = c.call(ctx, NativeReverse); e != nil {
		return nil, e
	}
	restored, e := c.poll(ctx, 60*time.Second, func(r NativeReceipt) (bool, error) { return r.Restored, nil })
	if e != nil {
		return nil, e
	}
	if e = c.phase(Restoration, restored); e != nil {
		return nil, e
	}
	recovery, stop := context.WithTimeout(ctx, 180*time.Second)
	defer stop()
	if e = b.live.wait(recovery, 180*time.Second, func(ctx context.Context) (bool, error) {
		if e := b.canary(ctx, false); e != nil {
			return false, e
		}
		return b.canary(ctx, true) == nil, nil
	}); e != nil {
		return nil, e
	}
	if e = c.commit(recovery); e != nil {
		return nil, e
	}
	return []CampaignCaseReceipt{{Scenario: IngressLoss, Check: "ingress_recovery_canary", Verdict: Pass}}, nil
}
func (b *campaignRuntime) canary(ctx context.Context, ingress bool) (failure error) {
	start := time.Now()
	code := 0
	completed := false
	mark := func() {
		if !completed {
			captureObservation(ctx)
			completed = true
		}
	}
	defer func() {
		mark()
		p := ProbeProof{Schema: semanticVersion, Origin: "canary", Probe: directCanary, HTTP: code, Status: Healthy, LatencyNS: int64(time.Since(start))}
		if ingress {
			p.Origin = "ingress"
			p.Probe = ingressCanary
		}
		if failure != nil {
			p.Status = Unavailable
			var f *liveFailure
			if errors.As(failure, &f) {
				p.Status = IdentityMismatch
			}
		}
		if b.emitProbe(p) != nil {
			failure = liveInvalid("collector")
		}
	}()
	f := b.o.Campaign.Guard.Faults
	base, host, want := f.CanaryBase, f.CanaryHost, f.CanaryBody
	if ingress {
		base, host, want = f.IngressBase, f.IngressHost, f.IngressBody
	}
	c, t := loopbackClient(base, 3*time.Second)
	defer t.CloseIdleConnections()
	r, e := http.NewRequestWithContext(ctx, "GET", strings.TrimSuffix(base, "/")+"/", nil)
	if e != nil {
		return liveInvalid("scope")
	}
	r.Host = host
	r.Header.Set("Accept-Encoding", "identity")
	x, e := c.Do(r)
	if e != nil {
		mark()
		if requestFailure(ctx, e) == TimedOut {
			return context.DeadlineExceeded
		}
		return errors.New("canary_unavailable")
	}
	defer x.Body.Close()
	code = x.StatusCode
	body, e := io.ReadAll(io.LimitReader(x.Body, 4097))
	mark()
	if e != nil {
		if requestFailure(ctx, e) == TimedOut {
			return context.DeadlineExceeded
		}
		return errors.New("canary_unavailable")
	}
	if e == nil && len(body) <= 4096 && (x.StatusCode == 404 || x.StatusCode == 502 || x.StatusCode == 503 || x.StatusCode == 504) {
		return errors.New("canary_unavailable")
	}
	if len(body) > 4096 || x.StatusCode != 200 || string(body) != want {
		return liveFail("runtime_identity")
	}
	return nil
}

func (b *campaignRuntime) registryFailure(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	f := b.o.Campaign.Guard.Faults
	if f == nil {
		return nil, liveInvalid("scope")
	}
	b.live.caseID = RuntimeCase
	a, tag, e := b.live.create(ctx, b.o.Campaign.Guard.RunID+"-registry", b.o.FixtureImage, false)
	if e != nil {
		return nil, e
	}
	if _, _, e = b.live.converged(ctx, a, b.o.FixtureImage); e != nil {
		return nil, e
	}
	c, e := b.beginNative(ctx, RegistryFailure, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	if emit(CampaignEvent{Type: "fault_intent", Scenario: RegistryFailure}) != nil {
		return nil, liveInvalid("collector")
	}
	r, e := c.call(ctx, NativeInject)
	if e != nil {
		return nil, e
	}
	if e = c.phase(Injection, r); e != nil {
		return nil, e
	}
	impaired, e := c.poll(ctx, 30*time.Second, func(r NativeReceipt) (bool, error) {
		if e := b.canary(ctx, false); e != nil {
			return false, e
		}
		return r.Impaired && r.Uncached, nil
	})
	if e != nil {
		return nil, e
	}
	if e = c.phase(Impairment, impaired); e != nil {
		return nil, e
	}
	key, e := liveKey()
	if e != nil {
		return nil, e
	}
	old, e := b.live.accept(ctx, a, f.UncachedImage, key, tag, "")
	if e != nil {
		return nil, e
	}
	var terminalHash string
	e = b.live.wait(ctx, 360*time.Second, func(ctx context.Context) (bool, error) {
		d, h, e := b.deployment(ctx, a.Name, old.ID)
		if e != nil {
			return false, e
		}
		if d.Generation != old.Generation || imageDigest(d.Image) != imageDigest(f.UncachedImage) {
			return false, liveFail("api_identity")
		}
		if d.Status == "succeeded" || d.Status == "success" {
			return false, liveFail("runtime_identity")
		}
		if d.Status == "failed" {
			terminalHash = h
			return true, nil
		}
		return false, nil
	})
	if e != nil {
		return nil, e
	}
	if _, e = c.call(ctx, NativeReverse); e != nil {
		return nil, e
	}
	restored, e := c.poll(ctx, 30*time.Second, func(r NativeReceipt) (bool, error) { return r.Restored, nil })
	if e != nil {
		return nil, e
	}
	if e = c.phase(Restoration, restored); e != nil {
		return nil, e
	}
	current, currentTag, e := b.replayTerminal(ctx, a, old, f.UncachedImage, key, tag, terminalHash)
	if e != nil {
		return nil, e
	}
	newKey, e := liveKey()
	if e != nil {
		return nil, e
	}
	fresh, e := b.live.accept(ctx, current, f.UncachedImage, newKey, currentTag, "")
	if e != nil || fresh.ID == old.ID {
		return nil, liveFail("effect_count")
	}
	a, proof, e := b.live.terminal(ctx, current, fresh, f.UncachedImage)
	if e != nil {
		return nil, e
	}
	if e = b.live.event("runtime", Pass, "ok", 200, a, fresh.ID, &proof); e != nil {
		return nil, e
	}
	_, h, e := b.deployment(ctx, a.Name, old.ID)
	if e != nil || h != terminalHash {
		return nil, liveFail("effect_count")
	}
	history, e := b.live.history(ctx, a.Name)
	if e != nil || len(history) != 2 {
		return nil, liveFail("effect_count")
	}
	if e = c.commit(ctx); e != nil {
		return nil, e
	}
	if e = b.live.delete(ctx, a); e != nil {
		return nil, e
	}
	out := []CampaignCaseReceipt{}
	for _, check := range RequiredChecks()[RegistryFailure] {
		out = append(out, CampaignCaseReceipt{Scenario: RegistryFailure, Check: check, Verdict: Pass})
	}
	return out, nil
}

// Replaying a terminal command must preserve both its durable result and the
// current runtime, even when desired C has never become runnable. Only the
// later distinct command is entitled to converge on C.
func (b *campaignRuntime) replayTerminal(ctx context.Context, a replayApp, old acceptance, image, key, tag, terminalHash string) (replayApp, string, error) {
	fail := func() (replayApp, string, error) { return replayApp{}, "", liveFail("effect_count") }
	before, beforeTag, e := b.http.app(ctx, a.Name)
	if e != nil {
		return replayApp{}, "", liveInvalid("collector")
	}
	if before.ID != a.ID || before.ProjectID != a.ProjectID || before.Name != a.Name || before.DesiredGeneration != old.Generation || before.Replicas != a.Replicas || before.DesiredRunState != a.DesiredRunState || imageDigest(before.Image) != imageDigest(image) {
		return fail()
	}
	d, h, e := b.deployment(ctx, a.Name, old.ID)
	if e != nil || d.Status != "failed" || h != terminalHash {
		return fail()
	}
	request := LabRequest{Action: LabRuntimeSnapshot, Application: a.Name, AppID: a.ID, Generation: old.Generation, Replicas: 1, Image: "c"}
	previous, e := b.live.labDo(ctx, request)
	if e != nil || !validRuntimeSnapshot(previous.Observation) {
		return fail()
	}
	body, _ := json.Marshal(struct {
		Image string `json:"image"`
	}{image})
	response, e := b.live.command(ctx, "/api/v1/apps/"+a.Name+"/deploy", body, tag, key)
	var replay acceptance
	if e != nil || response.code != 202 || strict(response.body, &replay) != nil || replay != old {
		return fail()
	}
	d, h, e = b.deployment(ctx, a.Name, old.ID)
	if e != nil || d.Status != "failed" || h != terminalHash {
		return fail()
	}
	current, currentTag, e := b.http.app(ctx, a.Name)
	if e != nil || current.ID != before.ID || current.ProjectID != before.ProjectID || current.Name != before.Name || current.DesiredGeneration != before.DesiredGeneration || current.Image != before.Image || current.DesiredRunState != before.DesiredRunState || current.Replicas != before.Replicas || currentTag != beforeTag {
		return fail()
	}
	runtime, e := b.live.labDo(ctx, request)
	if e != nil || !sameRuntimeSnapshot(previous.Observation, runtime.Observation) {
		return fail()
	}
	history, e := b.live.history(ctx, a.Name)
	if e != nil || len(history) != 1 || history[0].ID != old.ID {
		return fail()
	}
	return current, currentTag, nil
}
func (b *campaignRuntime) deployment(ctx context.Context, name, id string) (historyEntry, string, error) {
	r, e := b.http.call(ctx, "GET", "/api/v1/apps/"+name+"/deployments/"+id, nil, "", true)
	var d historyEntry
	var raw map[string]json.RawMessage
	if e != nil || r.code != 200 || selected(r.body, &d) != nil || d.ID != id || json.Unmarshal(r.body, &raw) != nil {
		return d, "", liveInvalid("collector")
	}
	canonical, _ := json.Marshal(raw)
	return d, hashLab(canonical), nil
}

func (b *campaignRuntime) offlineRestore(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	return b.maintenance(ctx, Restore, emit)
}
func (b *campaignRuntime) keyRotation(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	return b.maintenance(ctx, Rotation, emit)
}
func (b *campaignRuntime) maintenance(ctx context.Context, id ScenarioID, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	c, e := b.beginNative(ctx, id, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	resume, e := b.pauseIntent(ctx, c)
	if e != nil {
		return nil, e
	}
	defer resume()
	before, e := b.snapshots(ctx, "before", emit)
	if e != nil {
		return nil, e
	}
	if id == Restore {
		b.restorePending = true
	}
	// The exclusion window starts here, so the preparation still counts.
	if emit(CampaignEvent{Type: "fault_intent", Scenario: id}) != nil {
		return nil, liveInvalid("collector")
	}
	injected, e := c.call(ctx, NativeInject)
	if e != nil {
		return nil, e
	}
	if e = c.phase(Injection, injected); e != nil {
		return nil, e
	}
	if !injected.Impaired {
		return nil, liveInvalid("scope")
	}
	if e = c.phase(Impairment, injected); e != nil {
		return nil, e
	}
	if id == Rotation {
		old := b.http.currentCredential()
		fresh := b.o.Campaign.RotationKey
		if len(fresh.value) < 32 || fresh.value == old.value || hashLab([]byte(fresh.value)) != b.o.Campaign.Guard.Faults.RotationFingerprint {
			return nil, liveInvalid("scope")
		}
		test := b.o
		test.Credential = fresh
		client := newHTTPController(test)
		client.proofClass = "replacement"
		client.setObserver(b.http.observe)
		defer client.close()
		e = b.live.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
			r, e := client.call(ctx, "GET", "/api/v1/apps/"+b.http.apps[0].app.Name, nil, "", true)
			if e != nil || r.code != 200 {
				return false, nil
			}
			prior, e := b.http.call(ctx, "GET", "/api/v1/apps/"+b.http.apps[0].app.Name, nil, "", true)
			if e != nil {
				return false, nil
			}
			if prior.code != 401 {
				return false, liveFail("api_status")
			}
			return true, nil
		})
		if e != nil {
			return nil, e
		}
		b.http.setCredential(fresh)
		b.direct.setCredential(fresh)
		b.live.o.APIKey = fresh
	}
	ready, e := c.poll(ctx, 180*time.Second, func(r NativeReceipt) (bool, error) {
		return r.Restored && r.Observation != nil && r.Observation.ControlProcess != b.live.control.ControlProcess && b.publicHealthy(ctx), nil
	})
	if e != nil {
		return nil, e
	}
	if e = c.phase(Restoration, ready); e != nil {
		return nil, e
	}
	recovery, stop := context.WithTimeout(ctx, 300*time.Second)
	defer stop()
	if e = b.adoptNative(ready, false); e != nil {
		return nil, e
	}
	if e = b.workloadConverged(recovery, 300*time.Second); e != nil {
		return nil, e
	}
	after, e := b.snapshots(recovery, "after", emit)
	if e != nil {
		return nil, e
	}
	if !sameSnapshots(before, after) {
		return nil, liveFail("generation")
	}
	if id == Restore && (!digest.MatchString(ready.Data) || !digest.MatchString(ready.Volume)) {
		return nil, liveInvalid("collector")
	}
	if e = c.commit(recovery); e != nil {
		return nil, e
	}
	if id == Restore {
		b.restorePending = false
	}
	check := CheckID("distinct_volume_integrity_identity")
	if id == Rotation {
		check = "new_key_accepted_old_rejected"
	}
	return []CampaignCaseReceipt{{Scenario: id, Check: check, Verdict: Pass}}, nil
}

// A full disk rejects a write only once SQLite needs new blocks. Its WAL keeps
// about 4 MiB allocated and reuses it, so growing writes may first be accepted
// there. The real store rejected by write 76 from every sampled WAL position.
const pressureWrites = 160

func pressureEnvironment(run string, entries int) string {
	var env []string
	for k, v := range pressureValues(run, entries) {
		env = append(env, k+"="+v)
	}
	return environmentProof(env)
}

// pressureObserved names the synthetic payload that a service runs with. Other
// values get one fixed answer, because a hash of them would leave the target.
func pressureObserved(run string, env []string) string {
	proof := environmentProof(env)
	if n := len(env) - len(pressureValues(run, 0)); n >= 1 && n <= pressureWrites && proof == pressureEnvironment(run, n) {
		return proof
	}
	return hashLab([]byte("genesis-environment-unknown"))
}

func pressurePayload(run string, entries int) []byte {
	payload, _ := json.Marshal(struct {
		Env map[string]string `json:"env_vars"`
	}{pressureValues(run, entries)})
	return payload
}

func pressureValues(run string, entries int) map[string]string {
	env := map[string]string{"OPS_MARKER": run, "OPS_CRASH": "0"}
	for k := 0; k < entries; k++ {
		env[fmt.Sprintf("GENESIS_PRESSURE_%02d", k)] = strings.Repeat("x", 1024)
	}
	return env
}

// untilWriteRejected requires an actual server-side write failure. Exhausting
// the bound means the impairment was not shown, never a pass.
func untilWriteRejected(write func(entries int) (int, error)) error {
	for entries := 1; entries <= pressureWrites; entries++ {
		code, e := write(entries)
		if e != nil {
			return e
		}
		if code == 500 || code == 503 {
			return nil
		}
		if code != 202 {
			return liveFail("api_status")
		}
	}
	return liveInvalid("scope")
}

func (b *campaignRuntime) diskPressure(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = RuntimeCase
	a, _, e := b.live.create(ctx, b.o.Campaign.Guard.RunID+"-disk", b.o.FixtureImage, false)
	if e != nil {
		return nil, e
	}
	if _, _, e = b.live.converged(ctx, a, b.o.FixtureImage); e != nil {
		return nil, e
	}
	// The baseline is from before the fault. Each accepted write replaces it.
	_, tag, e := b.http.app(ctx, a.Name)
	if e != nil {
		return nil, liveInvalid("collector")
	}
	acknowledged, e := b.desiredState(ctx, a.Name, tag)
	if e != nil {
		return nil, e
	}
	c, e := b.beginNative(ctx, DiskPressure, emit)
	if e != nil {
		return nil, e
	}
	defer c.abort()
	resume, e := b.pauseIntent(ctx, c)
	if e != nil {
		return nil, e
	}
	defer resume()
	before, e := b.snapshots(ctx, "before", emit)
	if e != nil {
		return nil, e
	}
	// The exclusion window starts here, so the preparation still counts.
	if emit(CampaignEvent{Type: "fault_intent", Scenario: DiskPressure}) != nil {
		return nil, liveInvalid("collector")
	}
	injected, e := c.call(ctx, NativeInject)
	if e != nil || !injected.WriteFailed || !injected.Impaired {
		return nil, liveInvalid("scope")
	}
	if e = c.phase(Injection, injected); e != nil {
		return nil, e
	}
	if e = c.phase(Impairment, injected); e != nil {
		return nil, e
	}
	last, tag, e := b.http.app(ctx, a.Name)
	if e != nil {
		return nil, liveInvalid("collector")
	}
	accepted := 0
	if e = untilWriteRejected(func(entries int) (int, error) {
		r, e := b.http.call(ctx, "PATCH", "/api/v1/apps/"+a.Name, pressurePayload(b.o.Campaign.Guard.RunID, entries), tag, true)
		if e != nil {
			return 0, liveInvalid("collector")
		}
		if r.code != 202 {
			return r.code, nil
		}
		current, t, e := b.http.app(ctx, a.Name)
		if e != nil || current.ID != last.ID || current.DesiredGeneration != last.DesiredGeneration+1 {
			return 0, liveFail("generation")
		}
		last, tag = current, t
		// The response itself is the acknowledgement, not a later read.
		if acknowledged, e = desiredProof(r.body); e != nil {
			return 0, e
		}
		accepted = entries
		return r.code, nil
	}); e != nil {
		return nil, e
	}
	restored, e := c.call(ctx, NativeReverse)
	if e != nil || !restored.Restored {
		return nil, liveInvalid("collector")
	}
	if e = c.phase(Restoration, restored); e != nil {
		return nil, e
	}
	recovery, stop := context.WithTimeout(ctx, 180*time.Second)
	defer stop()
	if e = b.live.wait(recovery, 180*time.Second, func(ctx context.Context) (bool, error) { return b.publicHealthy(ctx), nil }); e != nil {
		return nil, e
	}
	current, currentTag, e := b.http.app(recovery, a.Name)
	if e != nil || current.ID != last.ID || current.DesiredGeneration != last.DesiredGeneration {
		return nil, liveFail("generation")
	}
	preserved, e := b.desiredState(recovery, a.Name, currentTag)
	if e != nil {
		return nil, e
	}
	if preserved != acknowledged {
		return nil, liveFail("generation")
	}
	_, runtime, e := b.live.converged(recovery, last, b.o.FixtureImage)
	if e != nil {
		return nil, e
	}
	if accepted > 0 && runtime.Observation.Environment != pressureEnvironment(b.o.Campaign.Guard.RunID, accepted) {
		return nil, liveFail("generation")
	}
	if e = b.workloadConverged(recovery, 180*time.Second); e != nil {
		return nil, e
	}
	after, e := b.snapshots(recovery, "after", emit)
	if e != nil || !sameSnapshots(before, after) {
		return nil, liveFail("generation")
	}
	if e = c.commit(recovery); e != nil {
		return nil, e
	}
	if e = b.live.delete(ctx, a); e != nil {
		return nil, e
	}
	return []CampaignCaseReceipt{{Scenario: DiskPressure, Check: "write_failure_acknowledged_state", Verdict: Pass}}, nil
}
