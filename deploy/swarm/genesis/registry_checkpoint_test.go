package genesis

import (
	"strings"
	"testing"
	"time"
)

func TestRegistryReaderRequiresBothTerminalCheckpointsAndFreshSuccessOrder(t *testing.T) {
	for _, mode := range []string{"missing_replay_terminal", "missing_final_terminal", "success_before_ack", "runtime_before_ack"} {
		t.Run(mode, func(t *testing.T) {
			base := newSemanticNativeModel(t, RegistryFailure)
			s := semanticCaseFixture(base.g, base.agent, base.witness, RegistryFailure, base.collector, base.watchdog, ExpectedBuild{})
			if err := s.verify(); err != nil {
				t.Fatal("positive real-order fixture rejected", err)
			}
			old := deploymentUUID
			fresh := "90000000-0000-4000-8000-000000000001"
			oldDetails := []int{}
			ack, success, runtime := -1, -1, -1
			for i, e := range s.e {
				if p := e.API; p != nil {
					if p.Ack != nil && p.Ack.ID == fresh {
						ack = i
					}
					if p.Deployment != nil {
						if p.Deployment.ID == old {
							oldDetails = append(oldDetails, i)
						}
						if p.Deployment.ID == fresh && p.Deployment.Status == "succeeded" {
							success = i
						}
					}
				}
				if e.Lab != nil && e.Lab.Action == LabApplication && e.Lab.Target != nil && e.Lab.Target.Generation == 3 {
					runtime = i
				}
			}
			if len(oldDetails) != 3 || ack < 0 || success < ack || runtime < success {
				t.Fatal("fixture lost checkpoint/order")
			}
			want := "registry_explicit_recovery"
			switch mode {
			case "missing_replay_terminal":
				at := oldDetails[1]
				s.e = append(s.e[:at], s.e[at+1:]...)
				want = "fresh_after_replay"
			case "missing_final_terminal":
				at := oldDetails[2]
				s.e = append(s.e[:at], s.e[at+1:]...)
			case "success_before_ack", "runtime_before_ack":
				at := success
				if mode == "runtime_before_ack" {
					at = runtime
				}
				event := s.e[at]
				s.e = append(s.e[:at], s.e[at+1:]...)
				s.e = append(s.e, CampaignEvent{})
				copy(s.e[ack+1:], s.e[ack:])
				s.e[ack] = event
				if mode == "success_before_ack" {
					want = "registry_success_before_fresh"
				} else {
					want = "registry_runtime_before_fresh_success"
				}
			}
			for i := range s.e {
				s.e[i].ElapsedNS = int64(i+1) * int64(time.Second)
			}
			if err := s.verify(); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("targeted checkpoint/order rule not enforced (%s): %v", mode, err)
			}
		})
	}
}
