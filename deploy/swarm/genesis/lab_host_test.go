package genesis

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

// This fixture speaks the real Moby client's negotiated Unix HTTP protocol.
// It is not an Engine/Swarm qualification or a substitute for native rehearsal.
type labEngineFixture struct {
	mu                 sync.Mutex
	g                  LabGuard
	mode               string
	foreign            map[string]any
	removed, mutations int
	stopped            bool
	signal             string
	killStatus         int
	volumeRoot         string
	volumeName         string
	volumeOwner        string
	controlSpec        *swarm.ServiceSpec
	controlInspects    int
	extra              func(http.ResponseWriter, *http.Request, string) bool
}

const labNode = "nnnnnnnnnnnnnnnnnnnnnnnnn"
const labAppService = "uuuuuuuuuuuuuuuuuuuuuuuuu"
const labForeignService = "fffffffffffffffffffffffff"

func (f *labEngineFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/_ping" {
		w.Header().Set("API-Version", "1.48")
		w.Header().Set("OSType", "linux")
		io.WriteString(w, "OK")
		return
	}
	p := regexp.MustCompile(`^/v[0-9.]+`).ReplaceAllString(r.URL.Path, "")
	if !strings.HasPrefix(r.URL.Path, "/v1.48/") {
		w.WriteHeader(500)
		return
	}
	if f.extra != nil && f.extra(w, r, p) {
		return
	}
	missing := func() { w.WriteHeader(404); io.WriteString(w, `{"message":"fixture missing"}`) }
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if p == "/info" {
		id, arch := f.g.EngineID, "aarch64"
		if f.mode == "engine" {
			id = "foreign-engine"
		}
		if f.mode == "platform" {
			arch = "x86_64"
		}
		write(map[string]any{"ID": id, "OSType": "linux", "OperatingSystem": "Ubuntu 24.04", "Architecture": arch, "Swarm": map[string]any{"LocalNodeState": "active", "ControlAvailable": true, "Nodes": 1, "Managers": 1, "NodeID": labNode}})
		return
	}
	if p == "/services/create" {
		f.mutations++
		var spec map[string]any
		if json.NewDecoder(r.Body).Decode(&spec) != nil {
			w.WriteHeader(400)
			return
		}
		f.foreign = spec
		write(map[string]string{"ID": labForeignService})
		return
	}
	if strings.HasPrefix(p, "/services/") {
		name := strings.TrimPrefix(p, "/services/")
		if name == f.g.ControlServiceID {
			if f.controlSpec != nil {
				write(swarm.Service{ID: f.g.ControlServiceID, Spec: *f.controlSpec})
				return
			}
			image := f.g.CandidateReference
			if f.mode == "candidate" {
				image = f.g.FixtureA
			}
			write(map[string]any{"ID": f.g.ControlServiceID, "Spec": map[string]any{"Name": "moduleos-system_moduleosd", "TaskTemplate": map[string]any{"ContainerSpec": map[string]any{"Image": image}}}})
			return
		}
		if name == "moduleos_"+f.g.RunID+"-foreign" || name == labForeignService {
			if f.foreign == nil {
				missing()
				return
			}
			if r.Method == "DELETE" {
				f.mutations++
				f.removed++
				f.foreign = nil
				w.WriteHeader(200)
				io.WriteString(w, `{}`)
				return
			}
			if f.mode == "foreign_changed" {
				f.foreign["Labels"] = map[string]string{"io.moduleos.genesis.run": "different-run"}
			}
			write(map[string]any{"ID": labForeignService, "Spec": f.foreign})
			return
		}
		if f.mode == "absent" || f.mode == "orphan" {
			missing()
			return
		}
		if f.mode == "unavailable" {
			w.WriteHeader(503)
			io.WriteString(w, `{"message":"not found but not definite absence"}`)
			return
		}
		owner := fixtureUUID
		if f.mode == "owner" {
			owner = "00000000-0000-4000-8000-000000000999"
		}
		generation := "1"
		if f.mode == "future_generation" {
			generation = "3"
		}
		write(map[string]any{"ID": labAppService, "Spec": map[string]any{"Name": name, "Labels": map[string]string{"moduleos.managed": "true", "moduleos.app.id": owner, "moduleos.generation": generation}, "Mode": map[string]any{"Replicated": map[string]any{"Replicas": 1}}, "TaskTemplate": map[string]any{"ContainerSpec": map[string]any{"Image": f.g.FixtureA, "Labels": map[string]string{"moduleos.task-template": strings.Repeat("a", 64)}, "Env": []string{"GENESIS_SETTING=current"}}}}})
		return
	}
	if p == "/tasks" {
		control := strings.Contains(r.URL.Query().Get("filters"), f.g.ControlServiceID)
		service, task, cid := labAppService, "app-task", strings.Repeat("b", 64)
		if control {
			service, task, cid = f.g.ControlServiceID, "control-task", strings.Repeat("c", 64)
		}
		makeTask := func(desired string) any {
			env, template := "GENESIS_SETTING=current", strings.Repeat("a", 64)
			if f.mode == "stale_env" {
				env = "GENESIS_SETTING=old"
			}
			if f.mode == "stale_template" {
				template = strings.Repeat("b", 64)
			}
			return map[string]any{"ID": task, "ServiceID": service, "NodeID": labNode, "DesiredState": desired, "Spec": map[string]any{"ContainerSpec": map[string]any{"Image": f.g.FixtureA, "Labels": map[string]string{"moduleos.task-template": template}, "Env": []string{env}}}, "Status": map[string]any{"State": "running", "ContainerStatus": map[string]any{"ContainerID": cid}}}
		}
		items := []any{makeTask("running")}
		if f.mode == "overlap" && !control {
			items = append(items, makeTask("shutdown"))
		}
		write(items)
		return
	}
	if p == "/containers/json" {
		if f.mode == "orphan" && (r.URL.Query().Get("all") == "1" || r.URL.Query().Get("all") == "true") {
			write([]any{map[string]any{"Id": strings.Repeat("b", 64), "State": "exited"}})
		} else {
			write([]any{})
		}
		return
	}
	if strings.HasPrefix(p, "/containers/") {
		if strings.HasSuffix(p, "/kill") {
			if r.Method != "POST" || !strings.Contains(p, strings.Repeat("c", 64)) || (r.URL.Query().Get("signal") != "SIGKILL" && r.URL.Query().Get("signal") != "SIGTERM") {
				w.WriteHeader(400)
				return
			}
			f.mutations++
			if f.killStatus != 0 {
				w.WriteHeader(f.killStatus)
				io.WriteString(w, `{"message":"untrusted internal failure"}`)
				return
			}
			f.stopped = true
			f.signal = r.URL.Query().Get("signal")
			w.WriteHeader(204)
			return
		}
		control := strings.Contains(p, strings.Repeat("c", 64))
		service, task, cid, image := labAppService, "app-task", strings.Repeat("b", 64), f.g.FixtureConfigA
		if control {
			service, task, cid, image = f.g.ControlServiceID, "control-task", strings.Repeat("c", 64), f.g.CandidateConfig
		}
		if f.mode == "image" && !control {
			image = f.g.FixtureConfigB
		}
		pid := 42
		if control {
			f.controlInspects++
			if f.mode == "pid_reuse" && f.controlInspects > 1 {
				pid = 43
			}
		}
		running := !control || !f.stopped
		exit := 0
		if control && f.stopped && f.signal == "SIGKILL" {
			exit = 137
		}
		volumeName := f.volumeName
		if volumeName == "" {
			volumeName = "fixture-data"
		}
		write(map[string]any{"Id": cid, "Image": image, "Mounts": []any{map[string]any{"Type": "volume", "Name": volumeName, "Source": f.volumeRoot, "Destination": "/var/lib/moduleos", "RW": true}}, "State": map[string]any{"Running": running, "ExitCode": exit, "Pid": pid, "StartedAt": "2026-11-30T00:00:00Z"}, "Config": map[string]any{"Labels": map[string]string{"com.docker.swarm.service.id": service, "com.docker.swarm.task.id": task, "moduleos.task-template": strings.Repeat("a", 64)}, "Env": []string{fmt.Sprintf("MAX_SSE_CONNECTIONS=%d", f.g.SSEGlobal), fmt.Sprintf("MAX_SSE_CONNECTIONS_PER_APP=%d", f.g.SSEPerApp)}}})
		return
	}
	if strings.HasPrefix(p, "/images/") {
		config := f.g.FixtureConfigA
		if strings.Contains(p, f.g.CandidateConfig) {
			config = f.g.CandidateConfig
		}
		source := f.g.Source
		if f.mode == "revision" {
			source = strings.Repeat("b", 40)
		}
		write(map[string]any{"Id": config, "Os": "linux", "Architecture": "arm64", "Config": map[string]any{"Labels": map[string]string{"org.opencontainers.image.revision": source}}, "RepoDigests": []string{f.g.CandidateReference}})
		return
	}
	if p == "/volumes/fixture-data" || (f.volumeName != "" && p == "/volumes/"+f.volumeName) {
		created := "2026-11-30T00:00:00Z"
		if f.mode == "volume_reuse" {
			created = "2026-11-30T00:00:01Z"
		}
		write(map[string]any{"Name": strings.TrimPrefix(p, "/volumes/"), "CreatedAt": created, "Mountpoint": f.volumeRoot, "Driver": "local", "Labels": map[string]string{"io.moduleos.genesis.run": f.volumeOwner}})
		return
	}
	w.WriteHeader(500)
}
func newLabEngineFixture(t *testing.T, g LabGuard) (*labHost, *labEngineFixture) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "genesis-engine-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "engine.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	f := &labEngineFixture{g: g}
	f.volumeRoot, _ = filepath.EvalSymlinks("/tmp")
	srv := &http.Server{Handler: f, ReadHeaderTimeout: time.Second}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	cli, err := client.New(client.WithHost("unix://" + path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	h := &labHost{g: g, cli: cli, services: map[string]string{}, boot: func() (string, error) { return fixtureUUID, nil }}
	if g.NativeHost == nil {
		h.g.NativeHost = &LabHostGuard{Name: "moduleos-genesis-lab", Machine: testDigest("machine")}
		h.nativeHost = func() bool { return true }
	}
	return h, f
}
func TestLabHostRealClientIdentityAndPhysicalApplication(t *testing.T) {
	for _, mode := range []string{"", "engine", "platform", "candidate", "revision", "owner", "image", "overlap", "stale_env", "stale_template"} {
		t.Run(mode, func(t *testing.T) {
			g := testLabGuard(t)
			host, f := newLabEngineFixture(t, g)
			f.mode = mode
			r := LabRequest{Action: LabApplication, Application: g.RunID + "-app", AppID: fixtureUUID, Generation: 1, Replicas: 1, Image: "a"}
			o, reason := host.perform(context.Background(), r)
			if mode == "" {
				if reason != "ok" || o.Running != 1 || o.Image != g.FixtureConfigA || o.ControlProcess == "" || o.Service != hashLab([]byte(labAppService)) {
					t.Fatalf("physical proof absent: %s", reason)
				}
			} else if reason == "ok" {
				t.Fatal("bad identity/overlapping runtime accepted")
			}
			if f.mutations != 0 {
				t.Fatal("read oracle mutated Engine")
			}
		})
	}
}
func TestLabHostAbsenceIsDefiniteAndOwnerScoped(t *testing.T) {
	g := testLabGuard(t)
	host, f := newLabEngineFixture(t, g)
	r := LabRequest{Action: LabApplication, Application: g.RunID + "-app", AppID: fixtureUUID, Generation: 1, Replicas: 1, Image: "a"}
	if _, reason := host.perform(context.Background(), r); reason != "ok" {
		t.Fatal(reason)
	}
	r.Action = LabAbsent
	for _, mode := range []string{"unavailable", "orphan", "absent"} {
		f.mu.Lock()
		f.mode = mode
		f.mu.Unlock()
		// The orphan variant needs a missing service as well as a live container.
		if mode == "orphan" {
			host.services[r.AppID] = labAppService
		}
		o, reason := host.perform(context.Background(), r)
		if mode == "absent" {
			if reason != "ok" || !o.Absent {
				t.Fatal("definite absence rejected", reason)
			}
		} else if reason == "ok" || o.Absent {
			t.Fatal("unknown/orphan accepted as absent")
		}
	}
	r.AppID = "00000000-0000-4000-8000-000000000999"
	if _, reason := host.perform(context.Background(), r); reason != "resource_missing" {
		t.Fatal("unknown incarnation accepted as absent")
	}
}

// The service may exist although its creation was never confirmed. Its token was
// durable before the request, so cleanup can still prove and remove it.
func TestLabHostForeignRemovalAfterLostCreation(t *testing.T) {
	for _, lost := range []string{"response", "inspection", "never_created", "replaced", "changed"} {
		for _, recovery := range []bool{false, true} {
			t.Run(fmt.Sprint(lost, recovery), func(t *testing.T) {
				g := testLabGuard(t)
				host, f := newLabEngineFixture(t, g)
				fail := func(w http.ResponseWriter) bool {
					w.WriteHeader(500)
					io.WriteString(w, `{"message":"lost"}`)
					return true
				}
				created := false
				f.extra = func(w http.ResponseWriter, r *http.Request, p string) bool {
					if p == "/services/create" {
						created = true
						if lost == "inspection" {
							return false
						}
						if lost != "never_created" {
							_ = json.NewDecoder(r.Body).Decode(&f.foreign)
						}
						return fail(w)
					}
					return created && lost == "inspection" && p == "/services/"+labForeignService && fail(w)
				}
				r := LabRequest{Action: LabForeignCreate, Application: g.RunID + "-foreign"}
				if _, reason := host.perform(context.Background(), r); reason != "transport" {
					t.Fatal("creation fixture", reason)
				}
				f.mu.Lock()
				f.extra = nil
				if lost == "changed" {
					f.foreign["Mode"] = map[string]any{"Replicated": map[string]any{"Replicas": 2}}
				}
				if lost == "replaced" {
					f.foreign["Labels"] = map[string]string{"io.moduleos.genesis.run": g.RunID}
				}
				f.mu.Unlock()
				host.recovery = recovery
				r.Action = LabForeignInspect
				if _, reason := host.perform(context.Background(), r); reason != "scope_invalid" {
					t.Fatal("unconfirmed service used as evidence", reason)
				}
				r.Action = LabForeignRemove
				o, reason := host.perform(context.Background(), r)
				if lost == "never_created" {
					// The request may still be in progress inside Docker.
					if reason != "not_converged" {
						t.Fatal("absence claimed while the create may finish", reason)
					}
					old := time.Now().Add(-2 * foreignCreateGrace)
					if err := os.Chtimes(filepath.Join(g.StateDir, "foreign.json"), old, old); err != nil {
						t.Fatal(err)
					}
					o, reason = host.perform(context.Background(), r)
				}
				if lost == "replaced" || lost == "changed" {
					if reason != "owner_mismatch" || f.removed != 0 {
						t.Fatal("service of someone else removed", reason)
					}
					return
				}
				if lost != "never_created" {
					if reason != "not_converged" || f.removed != 1 {
						t.Fatal("created service left behind", reason)
					}
					o, reason = host.perform(context.Background(), r)
				}
				if reason != "ok" || !o.Absent {
					t.Fatal("absence not proven", reason)
				}
			})
		}
	}
}

func TestLabHostForeignCreatePreserveAndImmutableRemoval(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint(changed), func(t *testing.T) {
			g := testLabGuard(t)
			host, f := newLabEngineFixture(t, g)
			r := LabRequest{Action: LabForeignCreate, Application: g.RunID + "-foreign"}
			created, reason := host.perform(context.Background(), r)
			if reason != "ok" || created.Spec == "" {
				t.Fatal("create", reason)
			}
			if changed {
				f.mu.Lock()
				f.mode = "foreign_changed"
				f.mu.Unlock()
			}
			r.Action = LabForeignInspect
			seen, reason := host.perform(context.Background(), r)
			if changed {
				if reason != "owner_mismatch" {
					t.Fatal("foreign mismatch not rejected", reason)
				}
				r.Action = LabForeignRemove
				_, reason = host.perform(context.Background(), r)
				if reason != "owner_mismatch" || f.removed != 0 {
					t.Fatal("changed foreign resource removed")
				}
				return
			}
			if reason != "ok" || seen.Spec != created.Spec {
				t.Fatal("fixture not preserved")
			}
			r.Action = LabForeignRemove
			if _, reason = host.perform(context.Background(), r); reason != "not_converged" {
				t.Fatal("absence claimed before inspect", reason)
			}
			f.mu.Lock()
			f.mode = "orphan"
			f.mu.Unlock()
			if _, reason = host.perform(context.Background(), r); reason != "not_converged" {
				t.Fatal("stopped foreign container ignored", reason)
			}
			f.mu.Lock()
			f.mode = ""
			f.mu.Unlock()
			removed, reason := host.perform(context.Background(), r)
			if reason != "ok" || !removed.Absent || f.removed != 1 {
				t.Fatal("removal proof", reason)
			}
		})
	}
}

func TestLabMarkerCommandScopeCannotExecuteArbitraryCommand(t *testing.T) {
	h := &labHost{g: testLabGuard(t)}
	for _, pair := range [][2]string{{"foreign", "marker-read"}, {strings.Repeat("b", 64), "sh"}, {strings.Repeat("b", 64), "marker-read;id"}} {
		if _, err := h.markerCommand(context.Background(), pair[0], pair[1]); err == nil {
			t.Fatal("unallowlisted exec")
		}
	}
}

func TestLabMarkerPreparationTraversalAndNoAdoption(t *testing.T) {
	g := testLabGuard(t)
	chowns := 0
	path, reason := prepareLabMarker(g, func(path string, uid, gid int) error {
		if path != filepath.Join(g.AppRoot, g.RunID, "marker") || uid != 65532 || gid != 65532 {
			t.Fatal("ownership scope")
		}
		chowns++
		return nil
	})
	if reason != "ok" || chowns != 1 {
		t.Fatal("preparation failed", reason)
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil || parent.Mode().Perm() != 0711 {
		t.Fatal("non-root daemon cannot traverse, or can write/list parent")
	}
	leaf, err := os.Stat(path)
	if err != nil || leaf.Mode().Perm() != 0755 {
		t.Fatal("fixture directory mode")
	}
	if _, reason := prepareLabMarker(g, func(string, int, int) error { t.Fatal("adopted directory"); return nil }); reason != "marker_exists" {
		t.Fatal("run adopted")
	}
}

func TestLabFixtureOwnershipIsSeparateFromPrivateJournalOwnership(t *testing.T) {
	g := testLabGuard(t)
	if !labDirectoryOwnedBy(g.AppRoot, false, uint32(os.Geteuid())) || labDirectoryOwnedBy(g.AppRoot, false, uint32(os.Geteuid()+1)) {
		t.Fatal("directory UID oracle ignored actual owner")
	}
	if os.Geteuid() != 65532 && labMarkerDirectory(g.AppRoot) {
		t.Fatal("non-fixture owner accepted")
	}
	if os.Geteuid() == 0 {
		// Runs only when the test environment already is root; never request sudo.
		path := filepath.Join(g.AppRoot, "owned-marker")
		if os.Mkdir(path, 0755) != nil || os.Chown(path, 65532, 65532) != nil {
			t.Fatal("fixture")
		}
		if !labMarkerDirectory(path) || labNoSymlinkDirectory(path, true) {
			t.Fatal("fixture UID rejected, or accepted as root journal")
		}
	}
}

func TestLabControlSignalsAreDedicatedScopedSingleUseAndWitnessed(t *testing.T) {
	for _, action := range []LabAction{LabControlKill, LabControlTerm} {
		t.Run(string(action), func(t *testing.T) {
			g := testLabGuard(t)
			g.NativeHost = &LabHostGuard{Name: "moduleos-genesis-lab", Machine: testDigest("machine")}
			h, f := newLabEngineFixture(t, g)
			identity, reason := h.identity(context.Background())
			if reason != "ok" {
				t.Fatal(reason)
			}
			process := identity.ControlProcess
			h.nativeHost = func() bool { return false }
			if _, reason := h.perform(context.Background(), LabRequest{Action: action, Process: process}); reason != "guard_invalid" || f.mutations != 0 {
				t.Fatal("wrong host signalled")
			}
			h.nativeHost = func() bool { return true }
			// A replacement gets no signal, and the single attempt stays unused.
			if _, reason := h.perform(context.Background(), LabRequest{Action: action, Process: testDigest("replaced")}); reason != "owner_mismatch" || f.mutations != 0 {
				t.Fatal("replacement process signalled", reason)
			}
			o, reason := h.perform(context.Background(), LabRequest{Action: action, Process: process})
			want := 137
			if action == LabControlTerm {
				want = 0
			}
			if reason != "ok" || !o.ControlStopped || !o.ControlExitKnown || o.ControlExitCode != want || f.mutations != 1 {
				t.Fatal("stop not genuinely witnessed", reason)
			}
			f.mu.Lock()
			f.stopped = false
			f.mu.Unlock()
			if _, reason := h.perform(context.Background(), LabRequest{Action: action, Process: process}); reason != "scope_invalid" || f.mutations != 1 {
				t.Fatal("duplicate signal accepted")
			}
		})
	}
}

func TestLabResourcesBindProcessAndFrozenVolumeBeforeReading(t *testing.T) {
	for _, mode := range []string{"", "volume_reuse", "pid_reuse", "outgoing_oom", "outgoing_removed"} {
		t.Run(mode, func(t *testing.T) {
			g := testLabGuard(t)
			root, _ := filepath.EvalSymlinks("/tmp")
			g.NativeHost = &LabHostGuard{Name: "moduleos-genesis-lab", Machine: testDigest("machine"), DataVolume: hashLab([]byte("fixture-data|2026-11-30T00:00:00Z|" + root))}
			h, f := newLabEngineFixture(t, g)
			f.mode = mode
			h.nativeHost = func() bool { return true }
			reads := 0
			// SDK protocol test only. Never read host PID 42 or host database files.
			h.resourceReader = func(_ context.Context, pid int, path string) (*CampaignResources, error) {
				if pid != 42 || path != root {
					t.Fatal("wrong read scope")
				}
				reads++
				return testCampaignResource(), nil
			}
			outgoing := strings.HasPrefix(mode, "outgoing_")
			if outgoing {
				old := strings.Repeat("d", 64)
				f.extra = func(w http.ResponseWriter, _ *http.Request, p string) bool {
					switch p {
					case "/containers/json":
						_ = json.NewEncoder(w).Encode([]any{map[string]string{"Id": old}, map[string]string{"Id": strings.Repeat("c", 64)}})
					case "/containers/" + old + "/json":
						if mode == "outgoing_removed" {
							w.WriteHeader(404)
							_, _ = io.WriteString(w, `{"message":"gone"}`)
							return true
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"Id": old, "State": map[string]any{"OOMKilled": true}})
					default:
						return false
					}
					return true
				}
			}
			o, reason := h.perform(context.Background(), LabRequest{Action: LabResources})
			if mode == "" || outgoing {
				if o.Resources != nil && o.Resources.OOMKilled != (mode == "outgoing_oom") {
					t.Fatal("memory kill of an outgoing task not reported exactly")
				}
				if reason != "ok" || o.Resources == nil || o.Resources.Process != o.ControlProcess || reads != 1 {
					t.Fatal("resource proof not bound", reason)
				}
			} else if reason == "ok" || reads != 0 {
				t.Fatal("resource scope mismatch read host")
			}
		})
	}
}

func TestLabResourcesOnUncommittedRestore(t *testing.T) {
	for _, tc := range []struct {
		name, stage, mode string
		wantSample        bool
	}{
		{name: "injected", stage: "injection_requested", wantSample: true},
		{name: "committed", stage: "committed", wantSample: true},
		{name: "prepared", stage: "prepared"},
		{name: "rolled_back", stage: "restored"},
		{name: "recreated_volume", stage: "injection_requested", mode: "volume_reuse"},
		{name: "foreign_owner", stage: "injection_requested", mode: "foreign_owner"},
		{name: "unauthorized_spec", stage: "injection_requested", mode: "foreign_spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := nativeTestGuard(t)
			root, err := filepath.EvalSymlinks("/tmp")
			if err != nil {
				t.Fatal(err)
			}
			copyName := g.RunID + "-restore"
			before := swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: "moduleos-system_moduleosd"},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
					Image: g.CandidateReference, Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: g.Faults.DataVolume, Target: "/var/lib/moduleos"}},
				}},
				Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64)}},
			}
			*before.Mode.Replicated.Replicas = 1
			desired := cloneSpec(before)
			desired.TaskTemplate.ContainerSpec.Mounts[0].Source = copyName
			allowed := []string{specHash(before), specHash(desired)}
			f := &labEngineFixture{g: g, volumeRoot: root, volumeName: copyName, volumeOwner: g.RunID, mode: tc.mode, controlSpec: &desired}
			switch tc.mode {
			case "foreign_owner":
				f.volumeOwner = "different-run"
			case "foreign_spec":
				desired.Labels = map[string]string{"unexpected": "change"}
			}
			cli, err := client.New(client.WithHTTPClient(&http.Client{Transport: proofRoundTrip(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				f.ServeHTTP(w, r)
				return w.Result(), nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			h := &labHost{g: g, cli: cli, boot: func() (string, error) { return fixtureUUID, nil }, nativeHost: func() bool { return true }}
			h.native = &nativeFaultHost{h: h}
			state := nativeState{
				Run: g.RunID, Scope: nativeScope(g), Scenario: Restore, Stage: tc.stage,
				OriginalBoot: testDigest("boot"), Lease: testDigest("lease"),
				Before: before, Allowed: allowed, OriginalVolume: g.Faults.DataVolume,
				VolumeName: copyName, VolumeIdentity: hashLab([]byte(copyName + "|2026-11-30T00:00:00Z|" + root)),
				Data: testDigest("verified-copy"), EffectStarted: tc.stage != "prepared", WriterStopped: tc.stage != "prepared",
			}
			if err := h.native.persist(&state); err != nil {
				t.Fatal(err)
			}
			reads := 0
			h.resourceReader = func(_ context.Context, pid int, path string) (*CampaignResources, error) {
				if pid != 42 || path != root {
					t.Fatal("wrong read scope")
				}
				reads++
				return testCampaignResource(), nil
			}
			o, reason := h.perform(context.Background(), LabRequest{Action: LabResources})
			if tc.wantSample {
				if reason != "ok" || o.Resources == nil || o.Resources.Process != o.ControlProcess || reads != 1 {
					t.Fatalf("expected process-bound resource sample, got %s (%d reads)", reason, reads)
				}
			} else if reason != "owner_mismatch" || reads != 0 {
				t.Fatalf("unsafe mount was not refused: %s (%d reads)", reason, reads)
			}
		})
	}
}

func TestHostLaneRequiresTheRunningContainerOnThePort(t *testing.T) {
	for _, mode := range []string{"running", "stopped", "other_port", "other_family", "routing_mesh", "no_task", "undeclared"} {
		t.Run(mode, func(t *testing.T) {
			g, _, _ := nativeTestGuard(t)
			h, f := newLabEngineFixture(t, g)
			h.nativeHost = func() bool { return true }
			id := strings.Repeat("c", 64)
			f.controlSpec = &swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: g.CandidateReference}}, EndpointSpec: &swarm.EndpointSpec{}}
			if mode != "undeclared" {
				f.controlSpec.EndpointSpec.Ports = []swarm.PortConfig{{Protocol: "tcp", TargetPort: 8080, PublishedPort: 19090, PublishMode: swarm.PortConfigPublishModeHost}}
			}
			if mode == "routing_mesh" {
				f.controlSpec.EndpointSpec.Ports[0].PublishMode = swarm.PortConfigPublishModeIngress
			}
			f.extra = func(w http.ResponseWriter, _ *http.Request, p string) bool {
				switch p {
				case "/tasks":
					tasks := []any{}
					if mode != "no_task" {
						tasks = append(tasks, map[string]any{"ID": "task", "ServiceID": g.ControlServiceID, "Status": map[string]any{"State": "running", "ContainerStatus": map[string]any{"ContainerID": id}}})
					}
					_ = json.NewEncoder(w).Encode(tasks)
				case "/containers/" + id + "/json":
					port := "19090"
					if mode == "other_port" {
						port = "19091"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Image": g.CandidateConfig, "State": map[string]any{"Running": mode != "stopped"}, "NetworkSettings": map[string]any{"Ports": map[string]any{"8080/tcp": []any{map[string]string{"HostIp": "127.0.0.1", "HostPort": port}}}}})
				default:
					return false
				}
				return true
			}
			if got := h.laneBound(context.Background(), map[bool]string{true: "::1", false: "127.0.0.1"}[mode == "other_family"], 19090); (got == id) != (mode == "running") || got != "" && got != id {
				t.Fatal(got)
			}
		})
	}
}
