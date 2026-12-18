package genesis

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

// A reversed fault is settled only once the running task uses the original
// mounts again. Only then are the aborted copy and secret removed.
func TestRecoverySettlesAbortedRestoreAndRotation(t *testing.T) {
	for _, mode := range []string{"restore", "still_mounted", "volume_reuse", "volume_owner", "running_user", "refused_restore", "rotation", "old_secret", "secret_owner", "refused_rotation"} {
		t.Run(mode, func(t *testing.T) {
			g, key, _ := nativeTestGuard(t)
			h, engine := newLabEngineFixture(t, g)
			h.nativeHost = func() bool { return true }
			h.recovery = true
			if mode == "volume_reuse" {
				engine.mode = mode
			}
			g.NativeHost.DataVolume = hashLab([]byte("fixture-data|2026-11-30T00:00:00Z|" + engine.volumeRoot))
			secret := &swarm.SecretReference{SecretID: strings.Repeat("s", 25), SecretName: "original", File: &swarm.SecretReferenceFileTarget{Name: "moduleos_api_key"}}
			engine.controlSpec = &swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "moduleos-system_moduleosd"}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: g.CandidateReference, Secrets: []*swarm.SecretReference{secret}}}}
			copyName, secretName := g.RunID+"-restore", g.RunID+"-api-key"
			if mode == "still_mounted" {
				engine.volumeName = copyName
			}
			volume, container, created := true, true, true
			engine.extra = func(w http.ResponseWriter, r *http.Request, p string) bool {
				owner := testDigest("lease")
				if mode == "volume_owner" || mode == "secret_owner" || strings.HasPrefix(mode, "refused") {
					owner = "" // same name and run, but not created by this fault
				}
				missing := func() bool {
					w.WriteHeader(404)
					io.WriteString(w, `{"message":"missing"}`)
					return true
				}
				switch {
				case p == "/volumes/"+copyName && r.Method == "DELETE":
					if container {
						t.Error("volume removed while a container refers to it")
					}
					volume = false
					w.WriteHeader(204)
				case p == "/volumes/"+copyName:
					if !volume {
						return missing()
					}
					json.NewEncoder(w).Encode(map[string]any{"Name": copyName, "Driver": "local", "Labels": map[string]string{"io.moduleos.genesis.run": g.RunID, "io.moduleos.genesis.lease": owner}})
				case p == "/containers/json" && strings.Contains(r.URL.Query().Get("filters"), copyName):
					state := "exited"
					if mode == "running_user" {
						state = "running"
					}
					json.NewEncoder(w).Encode([]any{map[string]any{"Id": strings.Repeat("d", 64), "State": state, "Labels": map[string]string{"com.docker.swarm.service.id": g.ControlServiceID}}})
				case p == "/containers/"+strings.Repeat("d", 64) && r.Method == "DELETE":
					container = false
					w.WriteHeader(204)
				case p == "/tasks/control-task":
					ref := *secret
					if mode == "old_secret" {
						ref.SecretName = secretName
					}
					json.NewEncoder(w).Encode(swarm.Task{ID: "control-task", ServiceID: g.ControlServiceID, Spec: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Secrets: []*swarm.SecretReference{&ref}}}})
				case strings.HasPrefix(p, "/secrets/") && r.Method == "DELETE":
					created = false
					w.WriteHeader(204)
				case p == "/secrets/"+secretName:
					if !created {
						return missing()
					}
					json.NewEncoder(w).Encode(map[string]any{"ID": strings.Repeat("r", 25), "Spec": map[string]any{"Name": secretName, "Labels": map[string]string{"io.moduleos.genesis.run": g.RunID, "io.moduleos.genesis.lease": owner}}})
				default:
					return false
				}
				return true
			}
			scenario := Restore
			if mode == "rotation" || mode == "old_secret" || mode == "secret_owner" || mode == "refused_rotation" {
				scenario = Rotation
			}
			n := &nativeFaultHost{h: h, key: key}
			s := &nativeState{Run: g.RunID, Scope: nativeScope(g), Scenario: scenario, Lease: testDigest("lease"), OriginalBoot: testDigest("boot"), Stage: "restored", EffectStarted: true, OriginalVolume: "fixture-data", VolumeName: copyName}
			s.Before = *engine.controlSpec
			if scenario == Rotation {
				s.VolumeName, s.SecretName = "", secretName
			}
			if strings.HasPrefix(mode, "refused") {
				// Injection found the name taken and never tried to create it.
				s.VolumeName, s.SecretName = "", ""
			}
			e := n.settle(context.Background(), s)
			// The handler runs on the server's goroutine.
			engine.mu.Lock()
			volumeLeft, containerLeft, secretLeft := volume, container, created
			engine.mu.Unlock()
			if strings.HasPrefix(mode, "refused") {
				if e != nil || !volumeLeft || !secretLeft || !containerLeft {
					t.Fatal("pre-existing resource blocks recovery or was removed", e)
				}
				return
			}
			if mode == "restore" || mode == "rotation" {
				if e != nil || mode == "restore" && volumeLeft || mode == "rotation" && secretLeft {
					t.Fatal("aborted fault left a resource", e)
				}
				if e = n.settle(context.Background(), s); e != nil {
					t.Fatal("settling is not repeatable", e)
				}
				return
			}
			if e == nil || !volumeLeft || !secretLeft || !containerLeft {
				t.Fatal("removed before it was proven unused", e)
			}
		})
	}
}

func TestNativeWatchdogRepeatsFailedReversal(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	h, _ := newLabEngineFixture(t, g)
	var mu sync.Mutex
	attempts := 0
	// The host check refuses twice, as an Engine does while it restarts.
	h.nativeHost = func() bool { attempts++; return attempts > 2 }
	n := &nativeFaultHost{h: h, key: key, mu: &mu, timers: map[ScenarioID]*time.Timer{}}
	s := &nativeState{Run: g.RunID, Scope: nativeScope(g), Scenario: DiskPressure, Lease: testDigest("lease"), OriginalBoot: testDigest("boot"), Stage: "prepared"}
	s.Allowed = []string{specHash(s.Before)}
	if e := n.persist(s); e != nil {
		t.Fatal(e)
	}
	mu.Lock()
	n.watch(DiskPressure, 0, time.Millisecond)
	mu.Unlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		v, e := n.state(DiskPressure)
		count := attempts
		mu.Unlock()
		if e == nil && v.Stage == "restored" {
			if count != 3 {
				t.Fatal("unexpected attempts", count)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("watchdog stopped after a failed reversal", count)
		}
	}
}

func TestStalledRestoreCopyDoesNotHoldTheReversal(t *testing.T) {
	n := &nativeFaultHost{}
	ctx, cancel := context.WithCancel(context.Background())
	release, started := make(chan struct{}), make(chan struct{})
	go func() { <-started; cancel() }()
	// The disk does not answer, so this work cannot see the cancellation.
	if e := n.offline(ctx, func() error { close(started); <-release; return nil }); !errors.Is(e, context.Canceled) {
		t.Fatal("the caller waited for the disk", e)
	}
	// The copy stays while something may still write to it.
	s := &nativeState{Run: "run", VolumeName: "run-restore", OriginalVolume: "original"}
	if e := n.removeRestoreCopy(context.Background(), s); e == nil || e.Error() != "native_io_pending" {
		t.Fatal("removed the copy during a write", e)
	}
	if n.offline(context.Background(), func() error { return nil }) == nil {
		t.Fatal("two offline operations at once")
	}
	close(release)
	for deadline := time.Now().Add(10 * time.Second); n.offlineBusy(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("ended work still counts")
		}
	}
	if e := n.offline(context.Background(), func() error { return nil }); e != nil {
		t.Fatal(e)
	}
}

func TestOnlyAValidLeaseAllowsTheFirstCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		arm  *WitnessArm
		want bool
	}{
		"none":    {nil, true},
		"invalid": {&WitnessArm{ExpiresUTC: "soon"}, true},
		"expired": {&WitnessArm{ExpiresUTC: time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)}, true},
		"valid":   {&WitnessArm{ExpiresUTC: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}, false},
	} {
		if (&nativeState{Arm: tc.arm}).expired() != tc.want {
			t.Error(name)
		}
	}
}

// A path that names another file by now must not identify the running process.
func TestExecutableProofIdentifiesTheRunningImage(t *testing.T) {
	if path := os.Getenv("GENESIS_EXECUTABLE_PROOF"); path != "" {
		before, e := executableProof()
		if e != nil || os.Rename(path+".next", path) != nil {
			t.Fatal("fixture", e)
		}
		after, e := executableProof()
		if runtime.GOOS == "linux" && (e != nil || after != before) || runtime.GOOS != "linux" && e == nil {
			t.Fatal("replaced path identified the process", e)
		}
		return
	}
	path, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if got, e := executableProof(); e != nil || got != hashLab(data) {
		t.Fatal("running image not identified", e)
	}
	copied := filepath.Join(t.TempDir(), "genesis.test")
	if os.WriteFile(copied, data, 0700) != nil || os.WriteFile(copied+".next", []byte("another program"), 0700) != nil {
		t.Fatal("fixture")
	}
	c := exec.Command(copied, "-test.run", "^TestExecutableProofIdentifiesTheRunningImage$")
	c.Env = append(os.Environ(), "GENESIS_EXECUTABLE_PROOF="+copied)
	if out, e := c.CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
}
