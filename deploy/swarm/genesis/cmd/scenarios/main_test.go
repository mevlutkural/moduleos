package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
)

func TestLiveCasesCLIRefusesUnsafeInputWithoutEcho(t *testing.T) {
	for _, args := range [][]string{nil, {"--unknown=private-value"}, {"--disposable-lab"}, {"--disposable-lab", "--single-controller", "--guard", "private-path", "--api-key-file", "private-key", "--bridge-key-file", "private-bridge", "--output", "private-output"}} {
		var output, diagnostic bytes.Buffer
		if code := run(context.Background(), args, &output, &diagnostic); code != 2 || strings.Contains(diagnostic.String(), "private-") || output.Len() != 0 {
			t.Fatal("unsafe invocation/echo", code)
		}
	}
}
func TestLiveCasesCLIExistingEvidenceNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	guard := filepath.Join(dir, "guard.json")
	key := filepath.Join(dir, "key")
	out := filepath.Join(dir, "evidence")
	digest := "sha256:" + strings.Repeat("a", 64)
	g := genesis.LabGuard{Schema: genesis.LabVersion, RunID: "genesis-aaaaaaaaaaaaaaaa", Platform: genesis.LinuxARM64, EngineID: "synthetic-test-engine", ControlServiceID: strings.Repeat("s", 25), CandidateReference: "fixture/candidate@" + digest, CandidateConfig: digest, Source: strings.Repeat("a", 40), FixtureA: "fixture/a@" + digest, FixtureB: "fixture/b@sha256:" + strings.Repeat("b", 64), FixtureConfigA: digest, FixtureConfigB: "sha256:" + strings.Repeat("b", 64), AppRoot: "/srv/fixture-apps", StateDir: "/run/fixture-agent", SSEGlobal: 4, SSEPerApp: 2}
	data, _ := json.Marshal(g)
	for path, content := range map[string][]byte{guard: data, key: []byte(strings.Repeat("k", 64)), out: []byte("preserve")} {
		if os.WriteFile(path, content, 0600) != nil {
			t.Fatal("fixture")
		}
	}
	args := []string{"--disposable-lab", "--single-controller", "--guard", guard, "--api-key-file", key, "--bridge-key-file", key, "--output", out}
	var output, diagnostic bytes.Buffer
	if code := run(context.Background(), args, &output, &diagnostic); code != 2 || diagnostic.String() != "live_cases_output_refused\n" {
		t.Fatal("existing output not refused", code, diagnostic.String())
	}
	data, _ = os.ReadFile(out)
	if string(data) != "preserve" {
		t.Fatal("evidence overwritten")
	}
}
