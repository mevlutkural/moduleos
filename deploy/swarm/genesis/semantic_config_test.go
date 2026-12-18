package genesis

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConfigurationInventoryTracksPublicConfigAndNeverHashesCredentials(t *testing.T) {
	file, e := parser.ParseFile(token.NewFileSet(), "../../../apps/control-plane/internal/config/config.go", nil, 0)
	if e != nil {
		t.Fatal(e)
	}
	keys := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		v, ok := n.(*ast.ValueSpec)
		if !ok || len(v.Names) != 1 || v.Names[0].Name != "environmentKeys" || len(v.Values) != 1 {
			return true
		}
		c, ok := v.Values[0].(*ast.CompositeLit)
		if !ok {
			t.Fatal("inventory shape")
		}
		for _, x := range c.Elts {
			lit, ok := x.(*ast.BasicLit)
			if !ok {
				t.Fatal("inventory literal")
			}
			k, e := strconv.Unquote(lit.Value)
			if e != nil {
				t.Fatal(e)
			}
			keys[k] = true
		}
		return false
	})
	if len(keys) != len(configurationKeys) {
		t.Fatal("public config inventory drift")
	}
	for _, k := range configurationKeys {
		if !keys[k] {
			t.Fatal("unknown inventory key")
		}
	}
	a, e := configurationProof([]string{"ENV=production", "MODULEOS_API_KEY_FILE=/run/secrets/moduleos_api_key", "MAX_SSE_CONNECTIONS=20", "HOST_PRIVATE_TOKEN=never-record-this"})
	if e != nil || !digest.MatchString(a) {
		t.Fatal("configuration hash")
	}
	b, e := configurationProof([]string{"MAX_SSE_CONNECTIONS=20", "MODULEOS_API_KEY_FILE=/run/secrets/moduleos_api_key", "ENV=production", "HOST_PRIVATE_TOKEN=another-private-value"})
	if e != nil || a != b {
		t.Fatal("order/unknown environment leaked into hash")
	}
	c, e := configurationProof([]string{"ENV=production", "MODULEOS_API_KEY_FILE=/run/secrets/moduleos_api_key", "MAX_SSE_CONNECTIONS=21"})
	if e != nil || a == c {
		t.Fatal("actual config change lost")
	}
	for _, env := range [][]string{{"API_KEY=must-not-be-hashed"}, {"MODULEOS_API_KEY=must-not-be-hashed"}, {"ENV=production", "ENV=production"}, {"API_KEY=", "API_KEY="}} {
		if _, e := configurationProof(env); e == nil {
			t.Fatal("credential/ambiguous config accepted")
		}
	}
}

func TestCheckpointConfigIsActualScopedPrivateWitnessConfiguration(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e == nil && withinPath("/tmp", root) {
		// Witness state under /tmp is refused by design, and that is where
		// Linux puts test directories.
		if root, e = os.MkdirTemp("/var/tmp", "genesis-config-"); e == nil {
			t.Cleanup(func() { os.RemoveAll(root) })
		}
	}
	if e != nil {
		t.Fatal(e)
	}
	os.Chmod(root, 0700)
	write := func(name string, v any) string {
		b, _ := json.Marshal(v)
		p := filepath.Join(root, name)
		if e := os.WriteFile(p, b, 0600); e != nil {
			t.Fatal(e)
		}
		return p
	}
	bridge := filepath.Join(root, "bridge")
	auth := filepath.Join(root, "auth")
	os.WriteFile(bridge, []byte(strings.Repeat("b", 64)), 0600)
	os.WriteFile(auth, []byte(strings.Repeat("w", 64)), 0600)
	c := WitnessConfig{Schema: WitnessVersion, GuardFile: write("guard.json", g), AgentBase: "http://127.0.0.1:19093", AgentKeyFile: bridge, AuthKeyFile: auth, SigningKeyFile: filepath.Join(root, "not-read-by-controller"), StateDir: root, Mode: ControllerFullRehearsal}
	i := CampaignInputs{Guard: g, LabBase: "http://127.0.0.1:19091", LabKey: Credential{strings.Repeat("b", 64)}, WitnessKey: Credential{strings.Repeat("w", 64)}}
	i.CheckpointJournal = write("witness.json", c)
	if !verifyCheckpointConfig(i, ControllerFullRehearsal) {
		t.Fatal("actual matching config refused")
	}
	for _, mode := range []string{"same-forward", "wrong-key", "wrong-scope", "wrong-mode", "dummy-file"} {
		t.Run(mode, func(t *testing.T) {
			v := c
			switch mode {
			case "same-forward":
				v.AgentBase = i.LabBase
			case "wrong-key":
				v.AuthKeyFile = bridge
			case "wrong-scope":
				other := g
				other.Source = strings.Repeat("b", 40)
				v.GuardFile = write("other-guard.json", other)
			case "wrong-mode":
				v.Mode = ControllerCampaign
			case "dummy-file":
				v.Schema = "passed"
			}
			x := i
			x.CheckpointJournal = write("case-"+mode+".json", v)
			if verifyCheckpointConfig(x, ControllerFullRehearsal) {
				t.Fatal("filename/declaration bypass")
			}
		})
	}
}
