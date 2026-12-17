package genesis

import (
	"context"
	"time"
)

// The real controller-side byte relay cuts only this observer's owned HTTP
// connections. No host/guest interface, firewall, SSH service or Engine changes.
func (b *campaignRuntime) observerPath(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	if b.pathRelay == nil || b.direct == nil {
		return nil, liveInvalid("scope")
	}
	before, err := b.live.labDo(ctx, LabRequest{Action: LabIdentity})
	if err != nil {
		return nil, err
	}
	if emit(CampaignEvent{Type: "fault_intent", Scenario: ObserverPath}) != nil {
		return nil, liveInvalid("collector")
	}
	setAvailable := func(available bool) {
		b.pathRelay.SetAvailable(available)
		if b.hostLaneRelay != nil {
			b.hostLaneRelay.SetAvailable(available)
		}
	}
	setAvailable(false)
	// Independent target state is untouched. If the controller dies, its relay
	// also disappears; no persistent target fault needs an unsafe repair command.
	watchdog := time.AfterFunc(30*time.Second, func() { setAvailable(true) })
	defer func() { watchdog.Stop(); setAvailable(true) }()
	witness := func(stage string, unavailable, direct bool) CampaignPathWitness {
		return CampaignPathWitness{stage, unavailable, direct, before.Observation.ControlProcess}
	}
	cut := witness("path_cut", false, false)
	if emit(CampaignEvent{Type: "fault", Scenario: ObserverPath, Fault: &CampaignFault{Phase: Injection, Path: &cut}}) != nil {
		return nil, liveInvalid("collector")
	}
	response, pathErr := b.http.call(ctx, "GET", "/api/v1/live", nil, "", false)
	if pathErr == nil || response.code != 0 {
		return nil, liveInvalid("scope")
	}
	for _, p := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
		r, err := b.direct.call(ctx, "GET", "/api/v1/"+string(p), nil, "", false)
		if err != nil || validateProbe(p, r.code, "application/json", "", r.body, b.o.Expected) != Healthy {
			return nil, liveInvalid("collector")
		}
	}
	if _, err = b.live.labDo(ctx, LabRequest{Action: LabIdentity}); err != nil {
		return nil, err
	}
	impairment := witness("path_unavailable", true, true)
	if emit(CampaignEvent{Type: "fault", Scenario: ObserverPath, Fault: &CampaignFault{Phase: Impairment, Path: &impairment}}) != nil {
		return nil, liveInvalid("collector")
	}
	setAvailable(true)
	restored := witness("path_recovered", false, true)
	if emit(CampaignEvent{Type: "fault", Scenario: ObserverPath, Fault: &CampaignFault{Phase: Restoration, Path: &restored}}) != nil {
		return nil, liveInvalid("collector")
	}
	err = b.live.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
		r, err := b.http.call(ctx, "GET", "/api/v1/live", nil, "", false)
		return err == nil && validateProbe(LiveProbe, r.code, "application/json", "", r.body, b.o.Expected) == Healthy, nil
	})
	if err != nil {
		return nil, err
	}
	proof, err := b.live.labDo(ctx, LabRequest{Action: LabIdentity})
	if err != nil {
		return nil, err
	}
	if err = b.live.event("runtime", Pass, "ok", 200, replayApp{}, "", &proof); err != nil {
		return nil, err
	}
	return []CampaignCaseReceipt{{Scenario: ObserverPath, Check: "observer_path_recovery", Verdict: Pass}}, nil
}
