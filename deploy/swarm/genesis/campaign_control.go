package genesis

import (
	"context"
	"fmt"
	"time"
)

func (b *campaignRuntime) stopAndRecover(ctx context.Context, scenario ScenarioID, action LabAction, emit func(CampaignEvent) error, drains ...func(context.Context) error) (LabReceipt, error) {
	before := b.live.control
	if emit(CampaignEvent{Type: "fault_intent", Scenario: scenario}) != nil {
		return LabReceipt{}, liveInvalid("collector")
	}
	r, err := b.lab.Do(ctx, LabRequest{Action: action, Process: before.ControlProcess})
	if err != nil {
		return r, liveLabFailure(r)
	}
	if b.live.checkControl(r) != nil || !r.Observation.ControlStopped || (action == LabControlTerm && (!r.Observation.ControlExitKnown || r.Observation.ControlExitCode != 0)) {
		return r, liveFail("runtime_identity")
	}
	for _, phase := range []Kind{Injection, Impairment} {
		if emit(CampaignEvent{Type: "fault", Scenario: scenario, Fault: &CampaignFault{Phase: phase, Lab: &r}}) != nil {
			return r, liveInvalid("collector")
		}
	}
	// A single completed signal is no longer active once its stopped process is
	// witnessed. Recovery starts now, not after the readiness wait has elapsed.
	if emit(CampaignEvent{Type: "fault", Scenario: scenario, Fault: &CampaignFault{Phase: Restoration, Lab: &r}}) != nil {
		return r, liveInvalid("collector")
	}
	b.recoveryDeadline = time.Now().Add(120 * time.Second)
	recoveryCtx, stop := context.WithDeadline(ctx, b.recoveryDeadline)
	defer stop()
	for _, drain := range drains {
		if drain == nil || drain(recoveryCtx) != nil {
			return r, liveInvalid("collector")
		}
	}
	var recovered LabReceipt
	err = b.live.wait(recoveryCtx, 120*time.Second, func(ctx context.Context) (bool, error) {
		for _, probe := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
			p, err := b.http.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", false)
			if err != nil {
				return false, nil
			}
			if validateProbe(probe, p.code, "application/json", "", p.body, b.o.Expected) != Healthy {
				return false, nil
			}
		}
		var err error
		recovered, err = b.lab.Do(ctx, LabRequest{Action: LabIdentity})
		if err != nil {
			if recovered.Reason == "not_converged" || recovered.Reason == "transport" {
				return false, nil
			}
			return false, liveInvalid("collector")
		}
		o := recovered.Observation
		if o.Configuration != before.Configuration {
			return false, liveFail("runtime_identity")
		}
		g := b.o.Campaign.Guard
		if o.Platform != g.Platform || o.Engine != before.Engine || o.Boot != before.Boot || o.Source != g.Source || o.ControlImage != g.CandidateConfig || o.CandidateManifest != imageDigest(g.CandidateReference) || o.SSEGlobal != g.SSEGlobal || o.SSEPerApp != g.SSEPerApp {
			return false, liveFail("runtime_identity")
		}
		if o.ControlProcess == "" || o.ControlTask == "" || o.ControlContainer == "" || o.ControlProcess == before.ControlProcess || o.ControlTask == before.ControlTask || o.ControlContainer == before.ControlContainer {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return recovered, err
	}
	b.live.control = recovered.Observation
	return recovered, nil
}

func (b *campaignRuntime) crash(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = RuntimeCase
	a, tag, err := b.live.create(ctx, b.o.Campaign.Guard.RunID+"-crash", b.o.FixtureImage, false)
	if err != nil {
		return nil, err
	}
	if _, _, err = b.live.converged(ctx, a, b.o.FixtureImage); err != nil {
		return nil, err
	}
	r, err := b.http.call(ctx, "POST", "/api/v1/apps/"+a.Name+"/scale", []byte(`{"replicas":2}`), tag, true)
	var ack struct {
		Operation  string `json:"operation"`
		Resource   string `json:"resource"`
		Status     string `json:"status"`
		Generation int64  `json:"generation"`
	}
	if err != nil {
		return nil, liveInvalid("collector")
	}
	if r.code != 202 || selected(r.body, &ack) != nil || ack.Operation != "scale" || ack.Status != "accepted" || ack.Resource != a.Name || ack.Generation != a.DesiredGeneration+1 || r.header.Get("ETag") != fmt.Sprintf(`"app:%s:%d"`, a.ID, ack.Generation) {
		return nil, liveFail("generation")
	}
	a.DesiredGeneration = ack.Generation
	a.Replicas = 2
	if err = b.live.event("cas_race", Pass, "ok", 202, a, "", nil); err != nil {
		return nil, err
	}
	proof, err := b.stopAndRecover(ctx, Crash, LabControlKill, emit)
	if err != nil {
		return nil, err
	}
	recovered, stop := context.WithDeadline(ctx, b.recoveryDeadline)
	defer stop()
	if _, _, err = b.live.converged(recovered, a, b.o.FixtureImage); err != nil {
		return nil, err
	}
	if err = b.live.event("runtime", Pass, "ok", 200, a, "", &proof); err != nil {
		return nil, err
	}
	if err = b.live.delete(ctx, a); err != nil {
		return nil, err
	}
	return []CampaignCaseReceipt{{Scenario: Crash, Check: "acknowledged_intent_survived", Verdict: Pass}}, nil
}

func (b *campaignRuntime) shutdown(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = RuntimeCase
	a, _, err := b.live.create(ctx, b.o.Campaign.Guard.RunID+"-shutdown", b.o.FixtureImage, false)
	if err != nil {
		return nil, err
	}
	if _, _, err = b.live.converged(ctx, a, b.o.FixtureImage); err != nil {
		return nil, err
	}
	held := []*liveStream{}
	defer func() {
		for _, s := range held {
			s.close()
		}
	}()
	for n := 0; n < 2; n++ {
		s, err := b.live.reuse(ctx, a)
		if err != nil {
			return nil, err
		}
		held = append(held, s)
	}
	if !liveHeldActive(held) {
		return nil, liveFail("sse_slot")
	}
	proof, err := b.stopAndRecover(ctx, Shutdown, LabControlTerm, emit, func(drainCtx context.Context) error {
		// Observe real remote termination before observing a replacement. The
		// original recovery deadline still bounds this drain; never force-close
		// clients to manufacture a successful shutdown.
		for _, s := range held {
			select {
			case <-s.done:
			case <-drainCtx.Done():
				return drainCtx.Err()
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Do not force-close clients to manufacture a graceful server-side drain.
	recovered, stop := context.WithDeadline(ctx, b.recoveryDeadline)
	defer stop()
	for _, s := range held {
		select {
		case <-s.done:
		case <-recovered.Done():
			return nil, liveInvalid("timeout")
		}
	}
	if _, _, err = b.live.converged(recovered, a, b.o.FixtureImage); err != nil {
		return nil, err
	}
	if err = b.live.event("runtime", Pass, "ok", 200, a, "", &proof); err != nil {
		return nil, err
	}
	if err = b.live.delete(ctx, a); err != nil {
		return nil, err
	}
	return []CampaignCaseReceipt{{Scenario: Shutdown, Check: "graceful_active_stream_shutdown", Verdict: Pass}}, nil
}
