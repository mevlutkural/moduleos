package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"
)

func onTargetGuard(g *LabGuard) {
	g.Platform = LinuxAMD64
	faults := *g.Faults
	faults.ControllerOnTarget = true
	g.Faults = &faults
}

func TestOneHourScheduleLastsAnHourWithEqualSteadyWindows(t *testing.T) {
	for _, onTarget := range []bool{false, true} {
		g := LabGuard{RunID: "genesis-aaaaaaaaaaaaaaaa"}
		cases := 17
		if onTarget {
			g.Faults = &NativeFaultGuard{ControllerOnTarget: true}
			cases = 16
		}
		b := &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}
		o := ControllerOptions{Mode: ControllerOneHour, Campaign: &CampaignInputs{Guard: g}}
		r := runCampaignWorkers(context.Background(), o, b, io.Discard, &campaignVirtualClock{at: time.Now()}, func(f func()) { f() })
		if r.End != "one_hour_completed" || r.Qualification != NotQualified || len(b.scenarios) != cases || r.ScheduledDurationNS != int64(time.Hour) {
			t.Fatalf("unexpected one-hour run: %+v", r)
		}
		ranReboot := false
		for _, id := range append(append([]ScenarioID{}, b.scenarios...), r.CompletedScenarios...) {
			ranReboot = ranReboot || id == Reboot
		}
		if ranReboot == onTarget || (len(r.OmittedScenarios) == 1) != onTarget || onTarget && r.OmittedScenarios[0] != Reboot {
			t.Fatal("omission not stated", r.CompletedScenarios, r.OmittedScenarios)
		}
		if shortestRun(ControllerOneHour, onTarget) != time.Hour {
			t.Fatal("the witness would accept less than an hour")
		}
	}
	// Long cases still get the complete late window, so the run grows.
	start, end := closingWindow(ControllerOneHour, int64(55*time.Minute))
	if end-start != oneHourSteady || end <= 74*time.Minute {
		t.Fatal("late window shortened", start, end)
	}
	if start, end = closingWindow(ControllerFastRehearsal, int64(11*time.Minute)); end-start != fastSteady {
		t.Fatal("fast rehearsal schedule changed")
	}
}

func TestOneHourIndependentRunsVerifyCompletely(t *testing.T) {
	if raceEnabled {
		t.Skip("single-goroutine transcript model; too slow under the race detector, covered by the ordinary test run")
	}
	for name, change := range map[string]func(*LabGuard){"arm64": func(*LabGuard) {}, "amd64 on target": onTargetGuard} {
		t.Run(name, func(t *testing.T) {
			m := newProofModelFor(t, change)
			_, a, w := nativeTestGuard(t)
			m.g.Faults.AgentPublic = base64.StdEncoding.EncodeToString(a.Public().(ed25519.PublicKey))
			m.g.Faults.WitnessPublic = base64.StdEncoding.EncodeToString(w.Public().(ed25519.PublicKey))
			m.s.AgentPublic, m.s.WitnessPublic = m.g.Faults.AgentPublic, m.g.Faults.WitnessPublic
			m.b.Candidate = signProof(m.s, m.keys["candidate"])
			// The other architecture has not run and has no proof yet.
			own := 0
			if m.g.Platform == LinuxARM64 {
				own = 1
			}
			m.b.Native = []ProofEnvelope{m.b.Native[own]}
			m.save(t)

			clock := &campaignVirtualClock{at: m.at.Add(time.Minute)}
			var data bytes.Buffer
			b := &completeModelBackend{signedModelBackend: &signedModelBackend{campaignTestBackend: &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}, g: m.g, agentKey: a, witnessKey: w, clock: clock, start: clock.at}, model: m, transcript: &data, mode: ControllerOneHour}
			result := runCampaignWorkers(context.Background(), ControllerOptions{Mode: ControllerOneHour, Campaign: &CampaignInputs{Guard: m.g}}, b, &data, clock, func(f func()) { f() })
			if result.End != "one_hour_completed" {
				t.Fatal(result)
			}
			r := VerifyCompleteCampaignEvidence(bytes.NewReader(data.Bytes()), m.g, ControllerOneHour, m.path, m.trustPath)
			onTarget := m.g.controllerOnTarget()
			if r.End != "one_hour_verified_not_release_approval" || r.Qualification != oneHourPass || !sameScenarios(r.OmittedScenarios, omittedScenarios(onTarget)) {
				t.Fatalf("complete one-hour run refused: %+v", r)
			}
			gate := CheckCampaignGate(bytes.NewReader(data.Bytes()), m.g, ControllerOneHour, m.path, m.trustPath)
			if gate.Status != "pass" {
				t.Fatalf("gate: %+v", gate)
			}
			raw, _ := json.Marshal(gate)
			if strings.Contains(string(raw), `"omitted_scenarios":["target_reboot"]`) != onTarget {
				t.Fatal("report does not state the omitted reboot")
			}
			for _, mode := range []ControllerMode{ControllerCampaign, ControllerFullRehearsal, ControllerFastRehearsal} {
				if v := VerifyCompleteCampaignEvidence(bytes.NewReader(data.Bytes()), m.g, mode, m.path, m.trustPath); v.End != "invalid_evidence" || v.Qualification != NotQualified {
					t.Fatal("one-hour evidence accepted as", mode, v)
				}
			}
			// The same transcript cannot claim the other placement.
			moved := m.g
			faults := *m.g.Faults
			faults.ControllerOnTarget = !onTarget
			moved.Faults = &faults
			if v := VerifyCompleteCampaignEvidence(bytes.NewReader(data.Bytes()), moved, ControllerOneHour, m.path, m.trustPath); v.Qualification != NotQualified || v.End != "invalid_evidence" {
				t.Fatal("placement changed after the run", v)
			}
		})
	}
}

func TestPlacementCannotSkipRebootElsewhere(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	for _, platform := range []Platform{LinuxARM64, LinuxAMD64} {
		for _, onTarget := range []bool{false, true} {
			v := g
			v.Platform = platform
			faults := *g.Faults
			faults.ControllerOnTarget = onTarget
			v.Faults = &faults
			if v.validate() != (platform == LinuxAMD64 || !onTarget) {
				t.Fatal("guard accepted placement", platform, onTarget)
			}
			for _, mode := range []ControllerMode{ControllerCampaign, ControllerFullRehearsal, ControllerFastRehearsal, ControllerOneHour} {
				want := !onTarget
				if mode == ControllerOneHour {
					want = onTarget == (platform == LinuxAMD64)
				}
				if placementAllowed(mode, v) != want {
					t.Fatal("placement", mode, platform, onTarget)
				}
			}
		}
	}
	machine := strings.Repeat("a", 32)
	g.NativeHost.Machine = hashLab([]byte(machine))
	target := g
	onTargetGuard(&target)
	lab, other := g.NativeHost.Name, strings.Repeat("b", 32)
	for _, c := range []struct {
		guard             LabGuard
		os, name, machine string
		want              bool
	}{
		{g, "darwin", "operator", "", true},
		{g, "darwin", lab, "", false},
		{g, "linux", "operator", other, true},
		{g, "linux", lab, machine, false},
		{g, "linux", "operator", machine, false},
		{g, "linux", "operator", "", false},
		{target, "linux", lab, machine, true},
		{target, "linux", lab, other, false},
		{target, "linux", "operator", machine, false},
		{target, "linux", "operator", other, false},
		{target, "darwin", lab, "", false},
	} {
		if placementMatches(c.guard, c.os, c.name, c.machine) != c.want {
			t.Fatal("placement identity", c.os, c.name, c.want)
		}
	}
	if !cgroupUnit("0::/system.slice/"+ControllerUnit+"\n", ControllerUnit) || cgroupUnit("0::/user.slice/user-0.slice/session-4.scope\n", ControllerUnit) || cgroupUnit("0::/system.slice/x-"+ControllerUnit+"\n", ControllerUnit) {
		t.Fatal("an operator session is not the supervised unit")
	}
}

func TestOnTargetAgentNeverPreparesReboot(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	onTargetGuard(&g)
	g.StateDir = t.TempDir()
	h, engine := newLabEngineFixture(t, g)
	h.nativeHost = func() bool { return true }
	n := &nativeFaultHost{h: h, key: key}
	r := n.execute(context.Background(), NativeRequest{Schema: NativeVersion, Run: g.RunID, Operation: NativePrepare, Scenario: Reboot, Nonce: strings.Repeat("a", 32)})
	if r.Reason == "ok" || r.Lease != "" || engine.mutations != 0 {
		t.Fatal("reboot prepared under its own controller", r.Stage, r.Reason)
	}
	if _, err := n.state(Reboot); err == nil {
		t.Fatal("refused reboot left a journal")
	}
}

func TestBundleNeedsNativeProofForItsOwnTarget(t *testing.T) {
	m := newProofModel(t) // linux/arm64 target
	both := m.b.Native
	for _, c := range []struct {
		native []ProofEnvelope
		want   bool
	}{{both, true}, {both[1:], true}, {both[:1], false}, {nil, false}, {[]ProofEnvelope{both[1], both[1]}, false}} {
		m.b.Native = c.native
		m.save(t)
		if _, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, m.s.Build, m.at); (e == nil) != c.want {
			t.Fatal("native proof coverage", len(c.native), c.want, e)
		}
	}
}

func TestWitnessRefusesShortOneHourCollection(t *testing.T) {
	for _, c := range []struct {
		target time.Duration
		want   string
	}{{time.Hour - time.Second, "refused"}, {time.Hour, "recorded"}} {
		w, _, _ := testWitness(t)
		w.mode = ControllerOneHour
		w.start = time.Now().Add(-c.target - time.Second)
		w.lastEvent = 1
		req := WitnessRequest{Schema: WitnessVersion, Run: w.g.RunID, Nonce: strings.Repeat("a", 32), Operation: WitnessCollectionEnd, Chunk: testDigest("chunk"), Tail: testDigest("tail"), First: 2, Last: 2, DurationNS: int64(c.target)}
		if r := w.execute(context.Background(), req, []byte("request")); r.Stage != c.want {
			t.Fatal("duration", c.target, r.Stage)
		}
	}
}

// The units are started by systemd, so their names, independence from Docker
// and failure chain are part of the on-target safety contract.
func TestOnTargetUnitsSurviveDockerAndReverseOnControllerExit(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("systemd", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	controller, witness, recovery := read(ControllerUnit), read(WitnessUnit), read("moduleos-genesis-recover.service")
	for name, unit := range map[string]string{"controller": controller, "witness": witness, "recover": recovery} {
		for _, line := range strings.Split(unit, "\n") {
			key, value, _ := strings.Cut(line, "=")
			switch key {
			case "Requires", "BindsTo", "PartOf", "Requisite", "After", "Before", "WantedBy":
				t.Fatal(name, "must not be ordered or stopped with another unit:", line)
			case "Restart":
				if value != "no" {
					t.Fatal(name, "cannot resume a run")
				}
			}
		}
	}
	for _, want := range []string{"--mode one-hour ", "ExecStopPost=/usr/bin/systemctl stop " + WitnessUnit, "OnFailure=moduleos-genesis-recover.service"} {
		if !strings.Contains(controller, want) {
			t.Fatal("controller unit lost", want)
		}
	}
	if !strings.Contains(recovery, "ExecStartPre=/usr/bin/systemctl stop "+WitnessUnit) || !strings.Contains(recovery, "--mode recover ") {
		t.Fatal("recovery may run beside the witness")
	}
}

func TestOnTargetFinalizeAcceptsOnlyTheRotatedSpec(t *testing.T) {
	spec := func(secret string) swarm.ServiceSpec {
		return swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Secrets: []*swarm.SecretReference{{SecretID: secret}}}}}
	}
	before, after := spec("old"), spec("new")
	s := &nativeState{Scenario: Rotation, Stage: "committed", Before: before, Allowed: []string{specHash(before), specHash(after)}}
	if !rotatedSpec(s, after) || rotatedSpec(s, before) || rotatedSpec(s, spec("other")) {
		t.Fatal("final service spec is not exact")
	}
	s.Stage = "restored"
	if rotatedSpec(s, after) {
		t.Fatal("uncommitted rotation accepted")
	}
}
