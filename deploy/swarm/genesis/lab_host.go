package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

type labHost struct {
	collector        string
	g                LabGuard
	cli              *client.Client
	services         map[string]string
	boot             func() (string, error)
	nativeHost       func() bool
	controlContainer string
	controlPID       int
	controlSpec      swarm.ServiceSpec
	resourceReader   func(context.Context, int, string) (*CampaignResources, error)
	native           *nativeFaultHost
	recovery         bool // a cleanup-only session took over
}
type labBody struct {
	io.ReadCloser
	remaining int64
}

func (b *labBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining == 0 {
		var probe [1]byte
		n, err := b.ReadCloser.Read(probe[:])
		if n > 0 {
			return 0, errors.New("lab_response_limit")
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func NewLabAgent(g LabGuard, key Credential) (*LabAgent, error) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 || !g.validate() || string(g.Platform) != "linux/"+runtime.GOARCH || len(key.value) < 32 {
		return nil, errors.New("lab_host_unsupported_or_invalid")
	}
	for _, path := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Lstat(path); err == nil {
			return nil, errors.New("lab_host_unsupported_or_invalid")
		}
	}
	if !labNoSymlinkDirectory(g.AppRoot, false) || !(&labHost{g: g}).dedicatedHost() {
		return nil, errors.New("lab_guard_invalid")
	}
	journal, err := openLabJournal(g)
	if err != nil {
		return nil, err
	}
	unlock, err := openLabGlobalLock()
	if err != nil {
		journal.close()
		return nil, err
	}
	cli, err := client.New(client.WithHost("unix:///var/run/docker.sock"), client.WithResponseHook(func(r *http.Response) {
		if r.Body != nil {
			r.Body = &labBody{r.Body, 1 << 20}
		}
	}))
	if err != nil {
		journal.close()
		unlock()
		return nil, errors.New("lab_engine_client_invalid")
	}
	collector, e := executableProof()
	if e != nil {
		cli.Close()
		journal.close()
		unlock()
		return nil, proofError()
	}
	h := &labHost{g: g, cli: cli, services: map[string]string{}, collector: collector, recovery: journal.recovering()}
	a := &LabAgent{guard: g, key: key, backend: h, journal: journal, unlock: unlock}
	if g.Faults != nil {
		signer, e := loadSigningKey(g.Faults.AgentSigningKeyFile, g.Faults.AgentPublic)
		if e != nil {
			cli.Close()
			journal.close()
			unlock()
			return nil, errors.New("lab_fault_signer_invalid")
		}
		h.native = &nativeFaultHost{h: h, key: signer, mu: &a.mu, timers: map[ScenarioID]*time.Timer{}}
		// An expired timer fires at once and may register its own repetition.
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, req := range requirements {
			if nativeScenario(req.id) {
				if state, e := h.native.state(req.id); e == nil && state.Arm != nil && state.Stage != "committed" {
					h.native.armTimer(state)
				}
			}
		}
	}
	return a, nil
}
func (h *labHost) close() error {
	if h.native != nil {
		h.native.closed = true
		for _, t := range h.native.timers {
			t.Stop()
		}
		if h.native.relay != nil {
			h.native.relay.Close()
		}
	}
	return h.cli.Close()
}

func (h *labHost) identity(ctx context.Context) (LabObservation, string) {
	info, err := h.cli.Info(ctx, client.InfoOptions{})
	o := LabObservation{}
	if err != nil {
		return o, "transport"
	}
	if info.Info.ID != h.g.EngineID || info.Info.OSType != "linux" || strings.Contains(info.Info.OperatingSystem, "OrbStack") || strings.Contains(info.Info.OperatingSystem, "Docker Desktop") || info.Info.Swarm.LocalNodeState != "active" || !info.Info.Swarm.ControlAvailable || info.Info.Swarm.Nodes != 1 || info.Info.Swarm.Managers != 1 {
		return o, "engine_mismatch"
	}
	arch := info.Info.Architecture
	validArch := (h.g.Platform == LinuxARM64 && (arch == "aarch64" || arch == "arm64")) || (h.g.Platform == LinuxAMD64 && (arch == "x86_64" || arch == "amd64"))
	if !validArch {
		return o, "platform_mismatch"
	}
	for _, option := range info.Info.SecurityOptions {
		if strings.Contains(option, "rootless") || strings.Contains(option, "userns") {
			return o, "engine_mismatch"
		}
	}
	s, err := h.cli.ServiceInspect(ctx, h.g.ControlServiceID, client.ServiceInspectOptions{})
	if err != nil {
		return o, "transport"
	}
	if s.Service.ID != h.g.ControlServiceID || s.Service.Spec.Name != "moduleos-system_moduleosd" || s.Service.Spec.TaskTemplate.ContainerSpec == nil || s.Service.Spec.TaskTemplate.ContainerSpec.Image != h.g.CandidateReference {
		return o, "candidate_mismatch"
	}
	tasks, err := h.cli.TaskList(ctx, client.TaskListOptions{Filters: client.Filters{}.Add("service", h.g.ControlServiceID).Add("desired-state", "running")})
	if err != nil {
		return o, "transport"
	}
	if len(tasks.Items) != 1 {
		return o, "not_converged"
	}
	t := tasks.Items[0]
	if t.ServiceID != h.g.ControlServiceID || t.NodeID != info.Info.Swarm.NodeID || t.Status.State != swarm.TaskStateRunning || t.Status.ContainerStatus == nil {
		return o, "not_converged"
	}
	c, err := h.cli.ContainerInspect(ctx, t.Status.ContainerStatus.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return o, "transport"
	}
	if c.Container.ID != t.Status.ContainerStatus.ContainerID || c.Container.State == nil || !c.Container.State.Running || c.Container.State.OOMKilled || c.Container.State.Pid <= 0 || c.Container.Image != h.g.CandidateConfig || c.Container.Config == nil || c.Container.Config.Labels["com.docker.swarm.service.id"] != h.g.ControlServiceID || c.Container.Config.Labels["com.docker.swarm.task.id"] != t.ID {
		return o, "candidate_mismatch"
	}
	image, err := h.cli.ImageInspect(ctx, h.g.CandidateConfig)
	if err != nil {
		return o, "transport"
	}
	if image.ID != h.g.CandidateConfig || image.Config == nil || image.Config.Labels["org.opencontainers.image.revision"] != h.g.Source || image.Os != "linux" || image.Architecture != strings.TrimPrefix(string(h.g.Platform), "linux/") {
		return o, "candidate_mismatch"
	}
	found := false
	for _, ref := range image.RepoDigests {
		found = found || ref == h.g.CandidateReference
	}
	if !found {
		return o, "candidate_mismatch"
	}
	o = LabObservation{ObservedUTC: time.Now().UTC().Format(time.RFC3339Nano), Platform: h.g.Platform, Engine: hashLab([]byte(h.g.EngineID)), ControlTask: hashLab([]byte(t.ID)), ControlContainer: hashLab([]byte(c.Container.ID)), ControlImage: h.g.CandidateConfig, CandidateManifest: imageDigest(h.g.CandidateReference), Source: h.g.Source}
	if len(s.Service.Spec.TaskTemplate.ContainerSpec.Command) != 0 || len(s.Service.Spec.TaskTemplate.ContainerSpec.Args) != 0 {
		return LabObservation{}, "candidate_mismatch"
	}
	o.Configuration, err = configurationProof(c.Container.Config.Env)
	if err != nil {
		return LabObservation{}, "candidate_mismatch"
	}
	readBoot := h.boot
	if readBoot == nil {
		readBoot = func() (string, error) {
			data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
			return strings.TrimSpace(string(data)), err
		}
	}
	boot, err := readBoot()
	if err != nil || !uuidText.MatchString(boot) {
		return LabObservation{}, "guard_invalid"
	}
	o.Boot = hashLab([]byte(boot))
	o.ControlProcess = hashLab([]byte(c.Container.ID + "|" + c.Container.State.StartedAt + "|" + strconv.Itoa(c.Container.State.Pid)))
	limits := map[string]int{"MAX_SSE_CONNECTIONS": 20, "MAX_SSE_CONNECTIONS_PER_APP": 3}
	seen := map[string]bool{}
	for _, env := range c.Container.Config.Env {
		key, value, ok := strings.Cut(env, "=")
		if !ok {
			continue
		}
		if strings.TrimPrefix(key, "MODULEOS_") == "SSE_MAX_DURATION" {
			// The server must not end a stream before the controller renews it.
			if d, err := time.ParseDuration(value); err != nil || d <= streamRollover {
				return LabObservation{}, "candidate_mismatch"
			}
		}
		if _, wanted := limits[key]; !wanted {
			continue
		}
		parsed, err := strconv.Atoi(value)
		if err != nil || seen[key] {
			return LabObservation{}, "candidate_mismatch"
		}
		seen[key] = true
		limits[key] = parsed
	}
	if limits["MAX_SSE_CONNECTIONS"] != h.g.SSEGlobal || limits["MAX_SSE_CONNECTIONS_PER_APP"] != h.g.SSEPerApp {
		return LabObservation{}, "candidate_mismatch"
	}
	o.SSEGlobal = h.g.SSEGlobal
	o.SSEPerApp = h.g.SSEPerApp
	h.controlContainer = c.Container.ID
	h.controlPID = c.Container.State.Pid
	h.controlSpec = s.Service.Spec
	return o, "ok"
}

func (h *labHost) perform(ctx context.Context, r LabRequest) (LabObservation, string) {
	// The journal already fenced the previous writer. Fence faults with it, also
	// when the checks below refuse this request.
	h.recovery = h.recovery || r.Action == LabRecover
	if !h.dedicatedHost() {
		return LabObservation{}, "guard_invalid"
	}
	o, reason := h.identity(ctx)
	if reason != "ok" {
		return o, reason
	}
	if ctx.Err() != nil {
		return o, "deadline"
	}
	switch r.Action {
	case LabRuntimeSnapshot:
		return h.applicationSnapshot(ctx, r, o)
	case LabResources:
		return h.resourceSample(ctx, o)
	case LabControlKill, LabControlTerm:
		// Swarm may have replaced the process that the controller observed. A
		// replacement gets no signal, and the single attempt stays unused.
		if r.Process != o.ControlProcess {
			return o, "owner_mismatch"
		}
		return h.stopControl(ctx, r.Action, o)
	case LabIdentity, LabRecover:
		return o, "ok"
	case LabPrepareMarker:
		path, reason := prepareLabMarker(h.g, os.Chown)
		if reason == "ok" {
			o.Mount = hashLab([]byte(path))
		}
		return o, reason
	case LabApplication, LabMarkerSeed, LabMarkerRead, LabAbsent:
		return h.application(ctx, r, o)
	case LabNoRuntime:
		return h.neverMaterialized(ctx, r, o)
	case LabMarkerCleanup:
		return h.cleanupMarker(ctx, r, o)
	case LabForeignCreate, LabForeignInspect, LabForeignRemove:
		return h.foreign(ctx, r, o)
	}
	return o, "scope_invalid"
}

func prepareLabMarker(g LabGuard, chown func(string, int, int) error) (string, string) {
	if !labNoSymlinkDirectory(g.AppRoot, false) {
		return "", "guard_invalid"
	}
	if _, err := os.Lstat(filepath.Join(g.AppRoot, g.RunID)); err == nil {
		return "", "marker_exists"
	} else if !os.IsNotExist(err) {
		return "", "scope_invalid"
	}
	if saveMarkerLedger(g, "intent") != nil {
		return "", "scope_invalid"
	}
	root := filepath.Join(g.AppRoot, g.RunID)
	// Root retains write ownership; the production UID can traverse, not list or
	// replace the parent. Explicit chmod makes this independent of root's umask.
	if err := os.Mkdir(root, 0711); err != nil {
		if os.IsExist(err) {
			return "", "marker_exists"
		}
		return "", "internal"
	}
	if saveMarkerLedger(g, "created") != nil {
		return "", "internal"
	}
	path := filepath.Join(root, "marker")
	if os.Chmod(root, 0711) != nil || os.Mkdir(path, 0755) != nil || os.Chmod(path, 0755) != nil || chown(path, 65532, 65532) != nil {
		return "", "internal"
	}
	// Sync each new entry's parent, including the run entry in existing AppRoot.
	for _, parent := range []string{path, root, g.AppRoot} {
		dir, err := os.Open(parent)
		if err != nil {
			return "", "internal"
		}
		syncErr, closeErr := dir.Sync(), dir.Close()
		if syncErr != nil || closeErr != nil {
			return "", "internal"
		}
	}
	if saveMarkerLedger(g, "prepared") != nil {
		return "", "internal"
	}
	return path, "ok"
}

func (h *labHost) application(ctx context.Context, r LabRequest, o LabObservation) (LabObservation, string) {
	s, err := h.cli.ServiceInspect(ctx, "moduleos_"+r.Application, client.ServiceInspectOptions{})
	if errdefs.IsNotFound(err) && r.Action == LabAbsent {
		old := h.services[r.AppID]
		if old == "" {
			return o, "resource_missing"
		}
		containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.id="+old)})
		if err != nil {
			return o, "transport"
		}
		if len(containers.Items) != 0 {
			return o, "not_converged"
		}
		o.Absent = true
		o.Service = hashLab([]byte(old))
		return o, "ok"
	}
	if errdefs.IsNotFound(err) {
		return o, "resource_missing"
	}
	if err != nil {
		return o, "transport"
	}
	service := s.Service
	if service.Spec.Labels["moduleos.managed"] != "true" || service.Spec.Labels["moduleos.app.id"] != r.AppID || service.Spec.Name != "moduleos_"+r.Application {
		return o, "owner_mismatch"
	}
	if r.Action == LabAbsent {
		return o, "not_converged"
	}
	ref, config := h.g.FixtureA, h.g.FixtureConfigA
	if r.Image == "b" {
		ref, config = h.g.FixtureB, h.g.FixtureConfigB
	}
	if r.Image == "c" {
		if h.g.Faults == nil {
			return o, "scope_invalid"
		}
		ref, config = h.g.Faults.UncachedImage, h.g.Faults.UncachedConfig
	}
	if service.Spec.Mode.Replicated == nil || service.Spec.Mode.Replicated.Replicas == nil || int(*service.Spec.Mode.Replicated.Replicas) != r.Replicas || service.Spec.Labels["moduleos.generation"] != strconv.FormatInt(r.Generation, 10) || service.Spec.TaskTemplate.ContainerSpec == nil || imageDigest(service.Spec.TaskTemplate.ContainerSpec.Image) != imageDigest(ref) {
		return o, "not_converged"
	}
	h.services[r.AppID] = service.ID
	tasks, err := h.cli.TaskList(ctx, client.TaskListOptions{Filters: client.Filters{}.Add("service", service.ID)})
	if err != nil {
		return o, "transport"
	}
	var ids []string
	var first container.InspectResponse
	running := 0
	for _, t := range tasks.Items {
		if t.Status.State != swarm.TaskStateRunning {
			continue
		}
		if t.DesiredState != swarm.TaskStateRunning {
			return o, "not_converged"
		}
		if t.ServiceID != service.ID || t.Status.ContainerStatus == nil {
			return o, "owner_mismatch"
		}
		currentTemplate := service.Spec.TaskTemplate
		templateID := currentTemplate.ContainerSpec.Labels["moduleos.task-template"]
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(templateID) || !reflect.DeepEqual(t.Spec.ContainerSpec, currentTemplate.ContainerSpec) || !reflect.DeepEqual(t.Spec.Networks, currentTemplate.Networks) || t.Spec.ForceUpdate != currentTemplate.ForceUpdate {
			return o, "not_converged"
		}
		c, err := h.cli.ContainerInspect(ctx, t.Status.ContainerStatus.ContainerID, client.ContainerInspectOptions{})
		if err != nil {
			return o, "transport"
		}
		if c.Container.ID != t.Status.ContainerStatus.ContainerID || c.Container.State == nil || !c.Container.State.Running || c.Container.State.OOMKilled || c.Container.State.Pid <= 0 || c.Container.Image != config || c.Container.Config == nil || c.Container.Config.Labels["com.docker.swarm.service.id"] != service.ID || c.Container.Config.Labels["com.docker.swarm.task.id"] != t.ID {
			return o, "fixture_mismatch"
		}
		if c.Container.Config.Labels["moduleos.task-template"] != templateID {
			return o, "not_converged"
		}
		image, err := h.cli.ImageInspect(ctx, config)
		if err != nil {
			return o, "transport"
		}
		if image.ID != config || image.Os != "linux" || image.Architecture != strings.TrimPrefix(string(h.g.Platform), "linux/") {
			return o, "fixture_mismatch"
		}
		if running == 0 {
			first = c.Container
		}
		running++
		ids = append(ids, t.ID+"|"+c.Container.ID+"|"+c.Container.State.StartedAt)
	}
	if running != r.Replicas {
		return o, "not_converged"
	}
	sort.Strings(ids)
	spec, _ := json.Marshal(service.Spec)
	o.Service = hashLab([]byte(service.ID))
	o.Spec = hashLab(spec)
	if r.Application == h.g.RunID+"-disk" {
		// Only this fixture needs the proof.
		o.Environment = pressureObserved(h.g.RunID, service.Spec.TaskTemplate.ContainerSpec.Env)
	}
	o.Task = hashLab([]byte(strings.Join(ids, "\n")))
	o.Image = config
	o.Generation = r.Generation
	o.Desired = r.Replicas
	o.Running = running
	if running == 1 {
		o.Container = hashLab([]byte(first.ID))
	}
	if r.Action == LabApplication {
		return o, "ok"
	}
	if running != 1 {
		return o, "not_converged"
	}
	source := filepath.Join(h.g.AppRoot, h.g.RunID, "marker")
	mounted := false
	for _, m := range first.Mounts {
		if m.Type == "bind" && m.Source == source && m.Destination == "/data" && m.RW {
			mounted = true
		}
	}
	if !mounted || !labMarkerDirectory(source) {
		return o, "owner_mismatch"
	}
	o.Mount = hashLab([]byte(source))
	action := "marker-read"
	if r.Action == LabMarkerSeed {
		action = "marker-seed"
	}
	data, err := h.markerCommand(ctx, first.ID, action)
	var marker struct {
		Code  int    `json:"code"`
		RunID string `json:"run_id"`
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
	}
	if err != nil || len(data) > 1024 || strict(data, &marker) != nil {
		return o, "transport"
	}
	if marker.Code == 409 {
		return o, "marker_exists"
	}
	if marker.Code == 404 {
		return o, "marker_absent"
	}
	if marker.Code != 200 || marker.RunID != h.g.RunID || marker.Hash != hashLab(markerContent(h.g.RunID)) || marker.Bytes != len(markerContent(h.g.RunID)) {
		return o, "marker_mismatch"
	}
	o.Marker = marker.Hash
	o.MarkerBytes = marker.Bytes
	return o, "ok"
}

type labCapture struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *labCapture) Write(p []byte) (int, error) {
	n := len(p)
	room := 8192 - b.buffer.Len()
	if len(p) > room {
		b.overflow = true
		p = p[:room]
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}
func (h *labHost) markerCommand(parent context.Context, containerID, action string) ([]byte, error) {
	if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(containerID) || (action != "marker-read" && action != "marker-seed") {
		return nil, errors.New("lab_marker_scope")
	}
	config := filepath.Join(h.g.StateDir, "empty-cli-config")
	if err := os.Mkdir(config, 0700); err != nil && !os.IsExist(err) {
		return nil, errors.New("lab_marker_scope")
	}
	if !labNoSymlinkDirectory(config, true) {
		return nil, errors.New("lab_marker_scope")
	}
	entries, err := os.ReadDir(config)
	if err != nil || len(entries) != 0 {
		return nil, errors.New("lab_marker_scope")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/docker", "--host", "unix:///var/run/docker.sock", "exec", "--user", "65532:65532", containerID, "/server", action)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "DOCKER_CONFIG=" + config}
	cmd.WaitDelay = time.Second
	var out, stderr labCapture
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if cmd.Run() != nil || ctx.Err() != nil || out.overflow || stderr.overflow {
		return nil, errors.New("lab_marker_command")
	}
	return out.buffer.Bytes(), nil
}

func foreignSpec(g LabGuard, name string, label map[string]string) swarm.ServiceSpec {
	replicas := uint64(1)
	return swarm.ServiceSpec{Annotations: swarm.Annotations{Name: name, Labels: label}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: g.FixtureA, Labels: label, Env: []string{"OPS_MARKER=" + g.RunID, "OPS_CRASH=0", "GENESIS_RUN_ID=" + g.RunID}}}, Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}}}
}

// foreignUnchanged compares what this run requested when it died before it could
// record the complete specification with the defaults that Docker adds. Callers
// also require that Swarm holds no previous specification: it was never updated.
func foreignUnchanged(a, want swarm.ServiceSpec) bool {
	c, w := a.TaskTemplate.ContainerSpec, want.TaskTemplate.ContainerSpec
	return c != nil && a.Mode.Replicated != nil && a.Mode.Replicated.Replicas != nil && *a.Mode.Replicated.Replicas == *want.Mode.Replicated.Replicas &&
		a.Name == want.Name && maps.Equal(a.Labels, want.Labels) && maps.Equal(c.Labels, w.Labels) && c.Image == w.Image && slices.Equal(c.Env, w.Env) &&
		len(c.Mounts)+len(c.Secrets)+len(c.Configs)+len(c.Command)+len(c.Args)+len(a.TaskTemplate.Networks) == 0 &&
		(a.EndpointSpec == nil || len(a.EndpointSpec.Ports) == 0)
}

// foreignCreateGrace is below the two minutes that cleanup keeps polling.
const foreignCreateGrace = time.Minute

func markerContent(run string) []byte { return []byte("moduleos-genesis-bind-v1\n" + run + "\n") }

func (h *labHost) foreign(ctx context.Context, r LabRequest, o LabObservation) (LabObservation, string) {
	name := "moduleos_" + r.Application
	path := filepath.Join(h.g.StateDir, "foreign.json")
	// The record grows with each step. The token precedes the create request, so
	// a service whose create response or inspection was lost stays provable.
	type record struct {
		Run   string `json:"run"`
		Token string `json:"token"`
		ID    string `json:"id"`
		Spec  string `json:"spec"`
	}
	const tokenLabel = "io.moduleos.genesis.foreign"
	var saved record
	if r.Action == LabForeignCreate {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return o, "scope_invalid"
		}
		if _, err := h.cli.ServiceInspect(ctx, name, client.ServiceInspectOptions{}); !errdefs.IsNotFound(err) {
			if err != nil {
				return o, "transport"
			}
			return o, "owner_mismatch"
		}
		token, err := freshNonce()
		if err != nil {
			return o, "internal"
		}
		saved = record{Run: h.g.RunID, Token: token}
		if savePrivate(path, saved) != nil {
			return o, "internal"
		}
		created, err := h.cli.ServiceCreate(ctx, client.ServiceCreateOptions{Spec: foreignSpec(h.g, name, map[string]string{"io.moduleos.genesis.run": h.g.RunID, tokenLabel: token}), QueryRegistry: false})
		if err != nil || !swarmID.MatchString(created.ID) {
			return o, "transport"
		}
		saved.ID = created.ID
		if savePrivate(path, saved) != nil {
			return o, "internal"
		}
		x, err := h.cli.ServiceInspect(ctx, created.ID, client.ServiceInspectOptions{})
		if err != nil {
			return o, "transport"
		}
		raw, _ := json.Marshal(x.Service.Spec)
		saved.Spec = hashLab(raw)
		if savePrivate(path, saved) != nil {
			return o, "internal"
		}
	} else {
		if h.recovery && r.Action == LabForeignRemove {
			// The run may have died before it created this service.
			if _, err := os.Lstat(path); os.IsNotExist(err) {
				_, err = h.cli.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
				if errdefs.IsNotFound(err) {
					o.Absent = true
					return o, "ok"
				}
				if err != nil {
					return o, "transport"
				}
				return o, "owner_mismatch"
			}
		}
		data, err := privateLabRead(path, 4096)
		if err != nil || strict(data, &saved) != nil || saved.Run != h.g.RunID || !labSession.MatchString(saved.Token) || saved.ID != "" && !swarmID.MatchString(saved.ID) || saved.Spec != "" && !digest.MatchString(saved.Spec) {
			return o, "scope_invalid"
		}
		if r.Action != LabForeignRemove && (saved.ID == "" || saved.Spec == "") {
			return o, "scope_invalid"
		}
		if saved.ID == "" {
			x, err := h.cli.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
			if errdefs.IsNotFound(err) {
				containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.name="+name)})
				if err != nil {
					return o, "transport"
				}
				// Docker may still finish a create request that timed out here.
				info, err := os.Stat(path)
				if len(containers.Items) != 0 || err != nil || time.Since(info.ModTime()) < foreignCreateGrace {
					return o, "not_converged"
				}
				o.Absent = true
				return o, "ok"
			}
			if err != nil {
				return o, "transport"
			}
			if !swarmID.MatchString(x.Service.ID) || x.Service.PreviousSpec != nil || !foreignUnchanged(x.Service.Spec, foreignSpec(h.g, name, map[string]string{"io.moduleos.genesis.run": h.g.RunID, tokenLabel: saved.Token})) {
				return o, "owner_mismatch"
			}
			// Removal below is by ID and must be repeatable after the service is gone.
			saved.ID = x.Service.ID
			if savePrivate(path, saved) != nil {
				return o, "internal"
			}
		}
	}
	target := name
	if r.Action == LabForeignRemove {
		target = saved.ID
	}
	x, err := h.cli.ServiceInspect(ctx, target, client.ServiceInspectOptions{})
	if errdefs.IsNotFound(err) && r.Action == LabForeignRemove {
		containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.id="+saved.ID)})
		if err != nil {
			return o, "transport"
		}
		if len(containers.Items) != 0 {
			return o, "not_converged"
		}
		o.Absent = true
		o.Service = hashLab([]byte(saved.ID))
		return o, "ok"
	}
	if err != nil {
		return o, "transport"
	}
	raw, _ := json.Marshal(x.Service.Spec)
	if x.Service.ID != saved.ID || x.Service.Spec.Labels["io.moduleos.genesis.run"] != h.g.RunID || x.Service.Spec.Labels[tokenLabel] != saved.Token || x.Service.Spec.Labels["moduleos.managed"] != "" || saved.Spec != "" && hashLab(raw) != saved.Spec || saved.Spec == "" && (x.Service.PreviousSpec != nil || !foreignUnchanged(x.Service.Spec, foreignSpec(h.g, name, map[string]string{"io.moduleos.genesis.run": h.g.RunID, tokenLabel: saved.Token}))) {
		return o, "owner_mismatch"
	}
	o.Service = hashLab([]byte(saved.ID))
	o.Spec = saved.Spec
	if r.Action == LabForeignRemove {
		if _, err := h.cli.ServiceRemove(ctx, saved.ID, client.ServiceRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			return o, "transport"
		}
		return o, "not_converged"
	}
	return o, "ok"
}
