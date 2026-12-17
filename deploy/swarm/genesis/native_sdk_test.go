package genesis

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

func TestNativePrepareSuppliesSignedSocketTurnoverBaseline(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	g.StateDir = t.TempDir()
	h, engine := newLabEngineFixture(t, g)
	h.nativeHost = func() bool { return true }
	one := uint64(1)
	engine.controlSpec = &swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: "moduleos-system_moduleosd"},
		Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
			Image:  g.CandidateReference,
			Mounts: []mount.Mount{{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock", ReadOnly: true}},
		}},
	}
	n := &nativeFaultHost{h: h, key: key}
	r := n.execute(context.Background(), NativeRequest{
		Schema: NativeVersion, Run: g.RunID, Operation: NativePrepare, Scenario: SocketLoss, Nonce: strings.Repeat("a", 32),
	})
	if r.Reason != "ok" || r.Stage != "prepared" || !r.verify(g.Faults.AgentPublic) {
		t.Fatalf("prepare did not return a valid signed receipt: %s/%s", r.Stage, r.Reason)
	}
	journal, err := n.state(SocketLoss)
	if err != nil {
		t.Fatal(err)
	}
	m := newCampaignMetrics(ControllerFullRehearsal, false)
	m.started = true
	m.observe(CampaignEvent{Type: "native", Scenario: SocketLoss, Native: &r, ElapsedNS: 1})
	ref := MaintenanceRef{SocketLoss, r.Lease, relaySetup}
	m.observe(CampaignEvent{Type: "maintenance", Scenario: SocketLoss, ElapsedNS: 2, Maintenance: &CampaignMaintenance{Ref: ref, Stage: "begin", CapturedNS: 2}})
	w := m.maintenance[ref]
	if m.invalid || w == nil || w.before.ControlProcess != journal.OriginalProcess || w.before.Boot != journal.OriginalBoot {
		t.Fatal("signed prepare did not establish the journaled control identity before relay setup")
	}
	if engine.mutations != 0 {
		t.Fatal("prepare mutated the engine")
	}
}

// A private Unix HTTP fixture exercises the negotiated SDK and submitted CAS
// body. It is not a Swarm rehearsal and cannot serve as native runtime proof.
func TestNativeServiceUpdatesUseCASAndNeverDropUnrelatedMounts(t *testing.T) {
	for _, mode := range []string{"normal", "foreign_spec", "foreign_candidate", "foreign_engine", "foreign_host"} {
		t.Run(mode, func(t *testing.T) {
			g, _, _ := nativeTestGuard(t)
			var mu sync.Mutex
			calls := 0
			one := uint64(1)
			spec := swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "moduleos-system_moduleosd"}, Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: g.CandidateReference, Mounts: []mount.Mount{{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock", ReadOnly: true}, {Type: mount.TypeVolume, Source: "data-a", Target: "/var/lib/moduleos"}}}}}
			current := cloneSpec(spec)
			if mode == "foreign_spec" {
				current.TaskTemplate.ContainerSpec.Env = []string{"CHANGED=true"}
			}
			if mode == "foreign_candidate" {
				current.TaskTemplate.ContainerSpec.Image = g.FixtureA
			}
			dir, e := os.MkdirTemp("/tmp", "genesis-native-sdk-")
			if e != nil {
				t.Fatal(e)
			}
			defer os.RemoveAll(dir)
			socket := filepath.Join(dir, "engine.sock")
			l, e := net.Listen("unix", socket)
			if e != nil {
				t.Fatal(e)
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/_ping" {
					w.Header().Set("API-Version", "1.48")
					w.Header().Set("OSType", "linux")
					io.WriteString(w, "OK")
					return
				}
				p := regexp.MustCompile(`^/v[0-9.]+`).ReplaceAllString(r.URL.Path, "")
				switch p {
				case "/info":
					id := g.EngineID
					if mode == "foreign_engine" {
						id = "different-engine"
					}
					json.NewEncoder(w).Encode(map[string]any{"ID": id, "Swarm": map[string]any{"ControlAvailable": true, "Nodes": 1, "Managers": 1}})
				case "/services/" + g.ControlServiceID:
					json.NewEncoder(w).Encode(swarm.Service{ID: g.ControlServiceID, Meta: swarm.Meta{Version: swarm.Version{Index: 9}}, Spec: current})
				case "/services/" + g.ControlServiceID + "/update":
					calls++
					if r.URL.Query().Get("version") != "9" {
						t.Error("CAS missing")
					}
					var update swarm.ServiceSpec
					if json.NewDecoder(r.Body).Decode(&update) != nil {
						t.Error("SDK body")
					}
					if len(update.TaskTemplate.ContainerSpec.Mounts) != 2 || update.TaskTemplate.ContainerSpec.Mounts[0].Source != "/owned/relay.sock" || !update.TaskTemplate.ContainerSpec.Mounts[0].ReadOnly || update.TaskTemplate.ContainerSpec.Mounts[1].Source != "data-a" {
						t.Error("mount replacement lost unrelated identity")
					}
					current = update
					io.WriteString(w, `{}`)
				default:
					t.Errorf("unexpected SDK route %s", p)
					w.WriteHeader(500)
				}
			})
			srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
			go srv.Serve(l)
			defer srv.Close()
			cli, e := client.New(client.WithHost("unix://" + socket))
			if e != nil {
				t.Fatal(e)
			}
			defer cli.Close()
			h := &labHost{g: g, cli: cli, nativeHost: func() bool { return mode != "foreign_host" }}
			n := &nativeFaultHost{h: h}
			s := &nativeState{Run: g.RunID, Scope: nativeScope(g), Scenario: SocketLoss, Lease: testDigest("lease"), Stage: "configured", Before: spec, Allowed: []string{specHash(spec)}, OriginalBoot: testDigest("boot")}
			update := cloneSpec(spec)
			update.TaskTemplate.ContainerSpec.Mounts[0].Source = "/owned/relay.sock"
			e = n.update(context.Background(), s, update)
			if mode == "normal" {
				if e != nil || calls != 1 {
					t.Fatal("expected scoped update", e)
				}
			} else if e == nil || calls != 0 {
				t.Fatal("foreign runtime mutated")
			}
			if spec.TaskTemplate.ContainerSpec.Mounts[0].Source != "/var/run/docker.sock" || !strings.HasPrefix(s.Allowed[0], "sha256:") {
				t.Fatal("snapshot changed")
			}
		})
	}
}
