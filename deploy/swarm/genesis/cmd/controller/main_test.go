package main

import (
	"bytes"
	"context"
	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflightExitOnlySucceedsForActualReadyResult(t *testing.T) {
	if preflightStatus(genesis.CampaignReadiness{End: "ready"}) != 0 {
		t.Fatal("ready preflight reported failure")
	}
	for _, r := range []genesis.CampaignReadiness{{End: "refused"}, {End: "ready", MissingGates: []genesis.GateID{"candidate"}}, {End: "ready", MissingHooks: []genesis.ScenarioID{genesis.Reboot}}, {End: "ready", MissingInputs: []string{"guard"}}} {
		if preflightStatus(r) != 2 {
			t.Fatal("incomplete preflight reported success")
		}
	}
}

func TestCLIRefusesCampaignWithoutCredentialsOrActions(t *testing.T) {
	for _, args := range [][]string{nil, {"--mode", "campaign"}} {
		var out, diagnostic bytes.Buffer
		if code := run(context.Background(), args, &out, &diagnostic); code != 2 || !strings.Contains(out.String(), `"qualification":"not_qualified"`) || !strings.Contains(out.String(), `"end":"preflight_refused"`) || diagnostic.Len() != 0 {
			t.Fatal("campaign bypassed preflight", code)
		}
	}
}

func TestCLIRefusesUnsafeInputAndExistingEvidenceWithoutEcho(t *testing.T) {
	for _, args := range [][]string{{"--unknown=private-token"}, {"--mode", "bad-private-mode"}, {"--mode", "rehearsal"}, {"--mode", "rehearsal", "--disposable-rehearsal", "--output", "private-path", "--key-file", "private-key", "--key-fd", "3"}} {
		var out, diagnostic bytes.Buffer
		if code := run(context.Background(), args, &out, &diagnostic); code != 2 || out.Len() != 0 || strings.Contains(diagnostic.String(), "private") {
			t.Fatal("unsafe CLI/argument echo", code)
		}
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	evidence := filepath.Join(dir, "evidence")
	if os.WriteFile(key, []byte(strings.Repeat("k", 64)), 0600) != nil || os.WriteFile(evidence, []byte("preserve"), 0600) != nil {
		t.Fatal("fixture")
	}
	args := []string{"--mode", "rehearsal", "--disposable-rehearsal", "--key-file", key, "--output", evidence}
	var out, diagnostic bytes.Buffer
	if code := run(context.Background(), args, &out, &diagnostic); code != 2 || diagnostic.String() != "controller_output_refused\n" {
		t.Fatal("existing evidence overwritten", code)
	}
	data, _ := os.ReadFile(evidence)
	if string(data) != "preserve" {
		t.Fatal("evidence changed")
	}
}
