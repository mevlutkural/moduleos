package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/mevlutkural/moduleos/deploy/swarm/operations"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// This private ledger is the only authority for reversal. Public requests never
// carry a spec, volume, secret, command, path, signal or container identifier.
type nativeState struct {
	Run             string              `json:"run"`
	Scope           string              `json:"scope"`
	Scenario        ScenarioID          `json:"scenario"`
	Lease           string              `json:"lease"`
	Stage           string              `json:"stage"`
	Before          swarm.ServiceSpec   `json:"before"`
	Allowed         []string            `json:"allowed"`
	OriginalBoot    string              `json:"original_boot"`
	OriginalProcess string              `json:"original_process"`
	VolumeName      string              `json:"volume_name"`
	VolumeIdentity  string              `json:"volume_identity"`
	OriginalVolume  string              `json:"original_volume"`
	Data            string              `json:"data"`
	Secret          string              `json:"secret"`
	SecretName      string              `json:"secret_name,omitempty"`
	Pressure        *nativeFileIdentity `json:"pressure,omitempty"`
	Arm             *WitnessArm         `json:"arm,omitempty"`
	EffectStarted   bool                `json:"effect_started"`
	WriterStopped   bool                `json:"writer_stopped"`
	Uncached        bool                `json:"uncached"`
	WriteFailed     bool                `json:"write_failed"`
}

// ownerLabels carry the random lease of this one fault, so a resource with the
// same name and run is not mistaken for the one this fault created, also when
// the agent stopped before it could record the new identity.
func (s *nativeState) ownerLabels() map[string]string {
	return map[string]string{"io.moduleos.genesis.run": s.Run, "io.moduleos.genesis.lease": s.Lease}
}
func (s *nativeState) owns(labels map[string]string) bool {
	return digest.MatchString(s.Lease) && labels["io.moduleos.genesis.run"] == s.Run && labels["io.moduleos.genesis.lease"] == s.Lease
}

type nativeFileIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}
type nativeFaultHost struct {
	h              *labHost
	key            ed25519.PrivateKey
	mu             *sync.Mutex // the same lock as normal agent observations
	closed         bool
	relay          *operations.Relay
	relayAvailable bool
	timers         map[ScenarioID]*time.Timer
	offlineIO      chan struct{} // closed when the latest offline read or copy ended
}

// offline runs file work that a stalled disk can block. At the end of ctx the
// caller continues and releases the agent lock, so a reversal can start. The
// work may only read the original volume and write the restore copy, which stays
// until the work has ended.
func (n *nativeFaultHost) offline(ctx context.Context, work func() error) error {
	if n.offlineBusy() {
		return errors.New("native_io_pending")
	}
	ended, result := make(chan struct{}), make(chan error, 1)
	n.offlineIO = ended
	go func() {
		defer close(ended)
		result <- work()
	}()
	select {
	case e := <-result:
		<-ended
		return e
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (n *nativeFaultHost) offlineBusy() bool {
	if n.offlineIO == nil {
		return false
	}
	select {
	case <-n.offlineIO:
		return false
	default:
		return true
	}
}

func loadSigningKey(path, expected string) (ed25519.PrivateKey, error) {
	b, err := privateLabRead(path, 256)
	if err != nil {
		return nil, errors.New("signer_invalid")
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != ed25519.PrivateKeySize {
		return nil, errors.New("signer_invalid")
	}
	if !bytes.Equal(ed25519.NewKeyFromSeed(k[:32]), k) || base64.StdEncoding.EncodeToString(ed25519.PrivateKey(k).Public().(ed25519.PublicKey)) != expected {
		return nil, errors.New("signer_invalid")
	}
	return ed25519.PrivateKey(k), nil
}
func specHash(s swarm.ServiceSpec) string { b, _ := json.Marshal(s); return hashLab(b) }
func cloneSpec(s swarm.ServiceSpec) swarm.ServiceSpec {
	b, _ := json.Marshal(s)
	var out swarm.ServiceSpec
	_ = json.Unmarshal(b, &out)
	return out
}
func (n *nativeFaultHost) path(id ScenarioID) string {
	return filepath.Join(n.h.g.StateDir, "native-"+string(id)+".json")
}

// discardStaged removes a staging file that a stopped writer never renamed. Only
// the renamed file is state, and no effect starts before its rename, so the
// abandoned bytes decide nothing. The caller holds the writer lock.
func discardStaged(path string) error {
	if e := os.Remove(path); e != nil && !os.IsNotExist(e) {
		return e
	}
	return nil
}
func savePrivate(path string, value any) error {
	b, e := json.Marshal(value)
	if e != nil {
		return e
	}
	if e = discardStaged(path + ".next"); e != nil {
		return e
	}
	f, e := os.OpenFile(path+".next", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	k, e := f.Write(b)
	if e == nil && k != len(b) {
		e = io.ErrShortWrite
	}
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e != nil {
		return e
	}
	if c != nil {
		return c
	}
	if e = os.Rename(path+".next", path); e != nil {
		return e
	}
	d, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func (n *nativeFaultHost) state(id ScenarioID) (*nativeState, error) {
	b, e := privateLabRead(n.path(id), 128<<10)
	var s nativeState
	if e != nil || strict(b, &s) != nil || s.Run != n.h.g.RunID || s.Scope != nativeScope(n.h.g) || s.Scenario != id || !digest.MatchString(s.Lease) || !digest.MatchString(s.OriginalBoot) || len(s.Allowed) == 0 || s.Allowed[0] != specHash(s.Before) {
		return nil, errors.New("native_state_invalid")
	}
	return &s, nil
}
func (n *nativeFaultHost) persist(s *nativeState) error { return savePrivate(n.path(s.Scenario), s) }
func (n *nativeFaultHost) engine(ctx context.Context) error {
	if !n.h.dedicatedHost() {
		return errors.New("native_host_invalid")
	}
	info, e := n.h.cli.Info(ctx, client.InfoOptions{})
	if e != nil || info.Info.ID != n.h.g.EngineID || !info.Info.Swarm.ControlAvailable || info.Info.Swarm.Nodes != 1 || info.Info.Swarm.Managers != 1 {
		return errors.New("native_engine_invalid")
	}
	return nil
}

// engineStarted waits for the actual Engine of the guard within the time that an
// agent request has left.
func (n *nativeFaultHost) engineStarted(ctx context.Context) error {
	ctx, stop := context.WithTimeout(ctx, 35*time.Second)
	defer stop()
	for {
		if nativeUnitActive(ctx, "docker.service") == "active" && n.engine(ctx) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("native_engine_not_started")
		case <-time.After(500 * time.Millisecond):
		}
	}
}
func (n *nativeFaultHost) control(ctx context.Context) (swarm.Service, error) {
	x, e := n.h.cli.ServiceInspect(ctx, n.h.g.ControlServiceID, client.ServiceInspectOptions{})
	if e != nil {
		return swarm.Service{}, e
	}
	s := x.Service
	if s.ID != n.h.g.ControlServiceID || s.Spec.Name != "moduleos-system_moduleosd" || s.Spec.TaskTemplate.ContainerSpec == nil || s.Spec.TaskTemplate.ContainerSpec.Image != n.h.g.CandidateReference || s.Spec.Mode.Replicated == nil || s.Spec.Mode.Replicated.Replicas == nil {
		return s, errors.New("native_control_invalid")
	}
	return s, nil
}
func (n *nativeFaultHost) target(ctx context.Context, s *nativeState) (swarm.Service, error) {
	if s.Scenario != IngressLoss {
		return n.control(ctx)
	}
	x, e := n.h.cli.ServiceInspect(ctx, n.h.g.Faults.IngressService, client.ServiceInspectOptions{})
	v := x.Service
	if e != nil || !nativeIngressTarget(n.h.g, v) {
		return v, errors.New("native_ingress_invalid")
	}
	return v, nil
}
func nativeIngressTarget(g LabGuard, v swarm.Service) bool {
	return g.Faults != nil && v.ID == g.Faults.IngressService && v.ID != g.ControlServiceID && v.Spec.Labels["io.moduleos.genesis.run"] == g.RunID && v.Spec.Labels["moduleos.managed"] != "true" && v.Spec.Labels["moduleos.app.id"] == "" && v.Spec.TaskTemplate.ContainerSpec != nil && v.Spec.TaskTemplate.ContainerSpec.Image == g.Faults.IngressImage && v.Spec.Mode.Replicated != nil && v.Spec.Mode.Replicated.Replicas != nil
}
func (n *nativeFaultHost) volume(ctx context.Context, name string) (string, string, error) {
	path, id, e := n.volumeIdentity(ctx, name)
	if e != nil || !labDirectoryOwnedBy(path, false, 0, 65532) {
		return "", "", errors.New("native_volume_invalid")
	}
	return path, id, nil
}

// volumeIdentity asks only the Engine. A reversal uses it, because the disk of
// the volume may not answer.
func (n *nativeFaultHost) volumeIdentity(ctx context.Context, name string) (string, string, error) {
	v, e := n.h.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	// The database check puts the path into a URI, where these have a meaning.
	if e != nil || v.Volume.Name != name || v.Volume.Driver != "local" || len(v.Volume.Options) != 0 || strings.ContainsAny(v.Volume.Mountpoint, "?#%") {
		return "", "", errors.New("native_volume_invalid")
	}
	return v.Volume.Mountpoint, hashLab([]byte(v.Volume.Name + "|" + v.Volume.CreatedAt + "|" + v.Volume.Mountpoint)), nil
}
func (n *nativeFaultHost) registryOwned(c container.InspectResponse) bool {
	f := n.h.g.Faults
	return c.ID == f.RegistryContainer && c.Name == "/"+f.RegistryName && c.Image == f.RegistryConfig
}
func (n *nativeFaultHost) activeVolume() string {
	if s, e := n.state(Restore); e == nil && s.Stage == "committed" {
		return s.VolumeIdentity
	}
	return n.h.g.NativeHost.DataVolume
}

// Restore must converge on the copied volume before it can commit. During
// that interval, authorize resource reads from the exact copy in the ledger
// only while the service is configured to use it.
func (n *nativeFaultHost) stagedRestoreVolume(name, identity string) bool {
	s, err := n.state(Restore)
	if err != nil || s.Stage != "injection_requested" || !s.EffectStarted || !s.WriterStopped ||
		!digest.MatchString(s.Data) || s.VolumeName != s.Run+"-restore" || s.OriginalVolume == name ||
		name != s.VolumeName || identity != s.VolumeIdentity || identity == n.h.g.NativeHost.DataVolume {
		return false
	}
	spec := n.h.controlSpec
	replicated := spec.Mode.Replicated
	if replicated == nil || replicated.Replicas == nil || *replicated.Replicas != 1 || !allowedSpec(s, spec) {
		return false
	}
	configured, ok := controlVolume(spec)
	return ok && configured == name
}

func controlVolume(s swarm.ServiceSpec) (string, bool) {
	if s.TaskTemplate.ContainerSpec == nil {
		return "", false
	}
	v := ""
	for _, m := range s.TaskTemplate.ContainerSpec.Mounts {
		if m.Target == "/var/lib/moduleos" {
			if v != "" || m.Type != mount.TypeVolume || m.Source == "" {
				return "", false
			}
			v = m.Source
		}
	}
	return v, v != ""
}
func (n *nativeFaultHost) preflight(ctx context.Context) error {
	g := n.h.g
	if g.Faults == nil || !g.Faults.valid(g) || n.engine(ctx) != nil {
		return errors.New("native_profile_invalid")
	}
	if e := nativeUnitsReady(ctx); e != nil {
		return e
	}
	c, e := n.control(ctx)
	if e != nil || *c.Spec.Mode.Replicated.Replicas != 1 {
		return errors.New("native_control_invalid")
	}
	v, ok := controlVolume(c.Spec)
	if !ok || v != g.Faults.DataVolume {
		return errors.New("native_volume_invalid")
	}
	p, id, e := n.volume(ctx, v)
	if e != nil || id != g.NativeHost.DataVolume || p != g.Faults.DiskMount {
		return errors.New("native_volume_invalid")
	}
	if nativeDiskBound(g.Faults.DiskMount, g.StateDir, g.Faults.DiskMaxBytes) != nil {
		return errors.New("native_storage_invalid")
	}
	r, e := n.h.cli.ContainerInspect(ctx, g.Faults.RegistryContainer, client.ContainerInspectOptions{})
	if e != nil || r.Container.ID != g.Faults.RegistryContainer || r.Container.Name != "/"+g.Faults.RegistryName || r.Container.Image != g.Faults.RegistryConfig || r.Container.State == nil || !r.Container.State.Running {
		return errors.New("native_registry_invalid")
	}
	if _, e = n.target(ctx, &nativeState{Scenario: IngressLoss}); e != nil {
		return e
	}
	key, e := CredentialFile(g.Faults.RotationKeyFile)
	if e != nil || hashLab([]byte(key.value)) != g.Faults.RotationFingerprint {
		return errors.New("native_rotation_invalid")
	}
	if _, e = n.h.cli.ImageInspect(ctx, g.Faults.UncachedImage); !errdefs.IsNotFound(e) {
		return errors.New("native_image_cached")
	}
	if _, e = n.h.cli.ImageInspect(ctx, g.Faults.UncachedConfig); !errdefs.IsNotFound(e) {
		return errors.New("native_image_cached")
	}
	if _, reason := n.h.identity(ctx); reason != "ok" {
		return errors.New("native_running_candidate_invalid")
	}
	actual, e := n.h.cli.ContainerInspect(ctx, n.h.controlContainer, client.ContainerInspectOptions{})
	if e != nil || actual.Container.Config == nil || !nativeDeploymentBudget(actual.Container.Config.Env) {
		return errors.New("native_deployment_budget_mismatch")
	}
	return n.registryImage(ctx)
}
func nativeDeploymentBudget(env []string) bool {
	value := 5 * time.Minute // exact pinned product default; the H10 wait is 360s
	found := false
	for _, entry := range env {
		key, raw, ok := strings.Cut(entry, "=")
		if !ok || key != "DEPLOYMENT_TIMEOUT" {
			continue
		}
		if found {
			return false
		}
		found = true
		d, e := time.ParseDuration(raw)
		if e != nil || d <= 0 || d > 5*time.Minute {
			return false
		}
		value = d
	}
	return value > 0 && value <= 5*time.Minute
}
func (n *nativeFaultHost) registryImage(ctx context.Context) error {
	f := n.h.g.Faults
	ref, hash, ok := strings.Cut(f.UncachedImage, "@")
	if !ok {
		return errors.New("registry_image_invalid")
	}
	host, repo, ok := strings.Cut(ref, "/")
	if !ok || strings.Contains(repo, "..") || strings.Trim(repo, "abcdefghijklmnopqrstuvwxyz0123456789-_/.") != "" || strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") || strings.Contains(repo, "//") {
		return errors.New("registry_image_invalid")
	}
	base, e := ObserverBase(f.RegistryBase)
	if e != nil {
		return e
	}
	u, _ := url.Parse(base)
	imageOrigin, err := url.Parse("http://" + host)
	if err != nil || imageOrigin.Port() != u.Port() || (imageOrigin.Hostname() != "127.0.0.1" && imageOrigin.Hostname() != "localhost" && imageOrigin.Hostname() != "::1") {
		return errors.New("registry_image_origin")
	}
	c, t := loopbackClient(base, 3*time.Second)
	defer t.CloseIdleConnections()
	r, e := http.NewRequestWithContext(ctx, "GET", base+"/v2/"+repo+"/manifests/"+hash, nil)
	if e != nil {
		return e
	}
	r.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	x, e := c.Do(r)
	if e != nil {
		return errors.New("registry_unavailable")
	}
	defer x.Body.Close()
	b, e := io.ReadAll(io.LimitReader(x.Body, 65537))
	var manifest struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if e != nil || x.StatusCode != 200 || len(b) > 65536 || hashLab(b) != hash || json.Unmarshal(b, &manifest) != nil || manifest.Config.Digest != f.UncachedConfig {
		return errors.New("registry_image_invalid")
	}
	return nil
}
func (n *nativeFaultHost) prepare(ctx context.Context, id ScenarioID, r *NativeReceipt) error {
	if !nativeScenario(id) || omitted(n.h.g.controllerOnTarget(), id) || n.engine(ctx) != nil {
		return errors.New("native_scope_invalid")
	}
	if _, e := os.Lstat(n.path(id)); !os.IsNotExist(e) {
		return errors.New("native_case_used")
	}
	for _, r := range requirements {
		if nativeScenario(r.id) {
			if _, e := os.Lstat(n.path(r.id)); os.IsNotExist(e) {
				continue
			}
			if s, e := n.state(r.id); e != nil || (s.Stage != "restored" && s.Stage != "committed") {
				return errors.New("native_fault_overlap")
			}
		}
	}
	o, reason := n.h.identity(ctx)
	if reason != "ok" {
		return errors.New("native_identity_invalid")
	}
	s := &nativeState{Run: n.h.g.RunID, Scope: nativeScope(n.h.g), Scenario: id, Stage: "prepared", OriginalBoot: o.Boot, OriginalProcess: o.ControlProcess}
	t, e := n.target(ctx, s)
	if e != nil {
		return e
	}
	s.Before = t.Spec
	s.Allowed = []string{specHash(t.Spec)}
	if id == SocketLoss && s.Allowed[0] != specHash(n.h.controlSpec) {
		return errors.New("native_control_changed")
	}
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return e
	}
	s.Lease = hashLab([]byte(s.Run + "|" + string(id) + "|" + hex.EncodeToString(nonce[:])))
	if id == RegistryFailure {
		if _, e = n.h.cli.ImageInspect(ctx, n.h.g.Faults.UncachedConfig); !errdefs.IsNotFound(e) {
			return errors.New("native_image_cached")
		}
		if e = n.registryImage(ctx); e != nil {
			return e
		}
		s.Uncached = true
	}
	if id == Restore || id == DiskPressure {
		v, ok := controlVolume(t.Spec)
		if !ok {
			return errors.New("native_volume_invalid")
		}
		p, identity, e := n.volume(ctx, v)
		if e != nil || identity != n.activeVolume() {
			return errors.New("native_volume_invalid")
		}
		s.OriginalVolume = v
		s.VolumeIdentity = identity
		if id == DiskPressure && (p != n.h.g.Faults.DiskMount || nativeDiskBound(p, n.h.g.StateDir, n.h.g.Faults.DiskMaxBytes) != nil) {
			return errors.New("native_storage_invalid")
		}
	}
	if e = n.persist(s); e != nil {
		return e
	}
	r.Lease = s.Lease
	r.OriginalSpec = s.Allowed[0]
	r.OriginalBoot = s.OriginalBoot
	if e = n.observe(ctx, s, r); e != nil {
		r.Reason = "owner_mismatch"
		return e
	}
	if id == SocketLoss {
		// Sign the same pre-effect identity that established this lease. The
		// relay-mount observation is only possible after configuration.
		r.CurrentBoot = o.Boot
		r.Observation = &o
	}
	r.Stage = s.Stage
	r.Reason = "ok"
	return nil
}
func allowedSpec(s *nativeState, v swarm.ServiceSpec) bool {
	h := specHash(v)
	for _, a := range s.Allowed {
		if a == h {
			return true
		}
	}
	return false
}

// rotatedSpec accepts only the spec that rotate wrote: the state lists the
// original first and exactly one replacement after it.
func rotatedSpec(s *nativeState, v swarm.ServiceSpec) bool {
	return s.Scenario == Rotation && s.Stage == "committed" && len(s.Allowed) == 2 && s.Allowed[0] == specHash(s.Before) && s.Allowed[0] != s.Allowed[1] && s.Allowed[1] == specHash(v)
}
func (n *nativeFaultHost) update(ctx context.Context, s *nativeState, spec swarm.ServiceSpec) error {
	if e := n.engine(ctx); e != nil {
		return e
	}
	t, e := n.target(ctx, s)
	if e != nil || !allowedSpec(s, t.Spec) {
		return errors.New("native_spec_changed")
	}
	h := specHash(spec)
	found := false
	for _, v := range s.Allowed {
		found = found || v == h
	}
	if !found {
		s.Allowed = append(s.Allowed, h)
	}
	if e = n.persist(s); e != nil {
		return e
	}
	// Also when the specification already matches: an earlier update with a lost
	// response may still be pending, and the new version makes Swarm refuse it.
	_, e = n.h.cli.ServiceUpdate(ctx, t.ID, client.ServiceUpdateOptions{Version: t.Version, Spec: spec, QueryRegistry: false})
	return e
}
func (n *nativeFaultHost) configure(ctx context.Context, s *nativeState) error {
	if s.Scenario != SocketLoss || s.Stage != "prepared" {
		return errors.New("native_scope_invalid")
	}
	path := filepath.Join(n.h.g.StateDir, "docker-relay.sock")
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		return errors.New("native_relay_exists")
	}
	r, e := operations.NewRelay(path, "/var/run/docker.sock")
	if e != nil {
		return e
	}
	n.relay = r
	n.relayAvailable = true
	if e = nativeSocketGroup(path); e != nil {
		r.Close()
		return e
	}
	spec := cloneSpec(s.Before)
	found := 0
	for i, m := range spec.TaskTemplate.ContainerSpec.Mounts {
		if m.Target == "/var/run/docker.sock" {
			if m.Type != mount.TypeBind || !m.ReadOnly || !nativeSameSocket(m.Source, "/var/run/docker.sock") {
				return errors.New("native_socket_invalid")
			}
			spec.TaskTemplate.ContainerSpec.Mounts[i].Source = path
			found++
		}
	}
	if found != 1 {
		return errors.New("native_socket_invalid")
	}
	s.Stage = "configured"
	return n.update(ctx, s, spec)
}
func (n *nativeFaultHost) inject(ctx context.Context, s *nativeState) error {
	if s.EffectStarted {
		return errors.New("native_effect_already_started")
	}
	if s.Scenario == SocketLoss {
		if s.Stage != "configured" || n.relay == nil {
			return errors.New("native_relay_invalid")
		}
	} else if s.Stage != "prepared" {
		return errors.New("native_state_invalid")
	}
	s.EffectStarted = true
	s.Stage = "injection_requested"
	if e := n.persist(s); e != nil {
		return e
	}
	switch s.Scenario {
	case SocketLoss:
		n.relay.SetAvailable(false)
		n.relayAvailable = false
		return nil
	case EngineRestart:
		return nativeUnitCommand(ctx, "restart_engine", n.h.g.RunID)
	case Reboot:
		return nativeUnitCommand(ctx, "reboot_guest", n.h.g.RunID)
	case RegistryFailure:
		c, e := n.h.cli.ContainerInspect(ctx, n.h.g.Faults.RegistryContainer, client.ContainerInspectOptions{})
		if e != nil || !n.registryOwned(c.Container) {
			return errors.New("native_registry_changed")
		}
		timeout := 5
		_, e = n.h.cli.ContainerStop(ctx, n.h.g.Faults.RegistryContainer, client.ContainerStopOptions{Timeout: &timeout})
		return e
	case IngressLoss:
		spec := cloneSpec(s.Before)
		zero := uint64(0)
		spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &zero}
		return n.update(ctx, s, spec)
	case DiskPressure:
		pinnedPath, pinnedIdentity, checkErr := n.volume(ctx, s.OriginalVolume)
		if checkErr != nil || pinnedPath != n.h.g.Faults.DiskMount || pinnedIdentity != s.VolumeIdentity || nativeDiskBound(pinnedPath, n.h.g.StateDir, n.h.g.Faults.DiskMaxBytes) != nil {
			return errors.New("native_storage_changed")
		}
		p, e := nativePressureCreate(n.h.g.Faults.DiskMount, n.h.g.RunID)
		if e != nil {
			return e
		}
		s.Pressure = &p
		if e = n.persist(s); e != nil {
			return e
		}
		e = nativePressureFill(ctx, n.h.g.Faults.DiskMount, n.h.g.RunID, p, n.h.g.Faults.DiskMaxBytes)
		if e == nil {
			s.WriteFailed = true
			return n.persist(s)
		}
		return e
	case Restore:
		return n.restoreCopy(ctx, s)
	case Rotation:
		return n.rotate(ctx, s)
	}
	return errors.New("native_scope_invalid")
}
func (n *nativeFaultHost) stopped(ctx context.Context) error {
	end := time.NewTimer(45 * time.Second)
	defer end.Stop()
	for {
		cs, e := n.h.cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", "com.docker.swarm.service.id="+n.h.g.ControlServiceID)})
		if e == nil && len(cs.Items) == 0 {
			old, inspectErr := n.h.cli.ContainerInspect(ctx, n.h.controlContainer, client.ContainerInspectOptions{})
			if errdefs.IsNotFound(inspectErr) || (inspectErr == nil && old.Container.State != nil && !old.Container.State.Running) {
				return nil
			}
		}
		t := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-end.C:
			t.Stop()
			return errors.New("native_writer_not_stopped")
		case <-t.C:
		}
	}
}
func (n *nativeFaultHost) restoreCopy(ctx context.Context, s *nativeState) error {
	spec := cloneSpec(s.Before)
	zero := uint64(0)
	spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &zero}
	if e := n.update(ctx, s, spec); e != nil {
		return e
	}
	if e := n.stopped(ctx); e != nil {
		return e
	}
	s.WriterStopped = true
	if e := n.persist(s); e != nil {
		return e
	}
	p, identity, e := n.volume(ctx, s.OriginalVolume)
	if e != nil || identity != s.VolumeIdentity {
		return errors.New("native_volume_changed")
	}
	users, e := n.h.cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("volume", s.OriginalVolume)})
	if e != nil || len(users.Items) != 0 {
		return errors.New("native_volume_in_use")
	}
	var before string
	if e = n.offline(ctx, func() (err error) { before, err = nativeDirectoryHash(ctx, p); return }); e != nil {
		return e
	}
	s.Data = before
	name := n.h.g.RunID + "-restore"
	if _, e = n.h.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(e) {
		return errors.New("native_restore_exists")
	}
	// The recorded name means that this fault tried to create the volume.
	s.VolumeName = name
	if e = n.persist(s); e != nil {
		return e
	}
	v, e := n.h.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: s.VolumeName, Driver: "local", Labels: s.ownerLabels()})
	if e != nil {
		return e
	}
	if v.Volume.Name != s.VolumeName || !s.owns(v.Volume.Labels) {
		return errors.New("native_restore_owner")
	}
	dst, vid, e := n.volume(ctx, s.VolumeName)
	if e != nil || dst == p || vid == identity {
		return errors.New("native_restore_not_distinct")
	}
	data, schema := s.Data, n.h.g.Faults.SchemaVersion
	if e = n.offline(ctx, func() error {
		if e := operations.CopyOfflineDirectory(p, dst); e != nil {
			return e
		}
		if after, e := nativeDirectoryHash(ctx, dst); e != nil || after != data {
			return errors.New("native_restore_bytes")
		}
		if e := nativeSyncDirectory(dst); e != nil {
			return e
		}
		if e := operations.CheckOfflineDatabase(filepath.Join(dst, "moduleos.db"), schema); e != nil {
			return e
		}
		if source, e := nativeDirectoryHash(ctx, p); e != nil || source != data {
			return errors.New("native_source_changed")
		}
		return nil
	}); e != nil {
		return e
	}
	s.VolumeIdentity = vid
	if e = n.persist(s); e != nil {
		return e
	}
	for i, m := range spec.TaskTemplate.ContainerSpec.Mounts {
		if m.Target == "/var/lib/moduleos" {
			spec.TaskTemplate.ContainerSpec.Mounts[i].Source = s.VolumeName
		}
	}
	one := uint64(1)
	spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &one}
	return n.update(ctx, s, spec)
}
func (n *nativeFaultHost) rotate(ctx context.Context, s *nativeState) error {
	key, e := CredentialFile(n.h.g.Faults.RotationKeyFile)
	if e != nil || hashLab([]byte(key.value)) != n.h.g.Faults.RotationFingerprint {
		return errors.New("native_rotation_key")
	}
	name := n.h.g.RunID + "-api-key"
	if _, e = n.h.cli.SecretInspect(ctx, name, client.SecretInspectOptions{}); !errdefs.IsNotFound(e) {
		return errors.New("native_secret_exists")
	}
	// The recorded name means that this fault tried to create the Secret.
	s.SecretName = name
	if e = n.persist(s); e != nil {
		return e
	}
	v, e := n.h.cli.SecretCreate(ctx, client.SecretCreateOptions{Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: name, Labels: s.ownerLabels()}, Data: []byte(key.value)}})
	if e != nil || !swarmID.MatchString(v.ID) {
		return errors.New("native_secret_create")
	}
	s.Secret = v.ID
	if e = n.persist(s); e != nil {
		return e
	}
	spec := cloneSpec(s.Before)
	found := 0
	for i, ref := range spec.TaskTemplate.ContainerSpec.Secrets {
		if ref.File != nil && ref.File.Name == "moduleos_api_key" {
			x := *ref
			x.SecretID = v.ID
			x.SecretName = name
			spec.TaskTemplate.ContainerSpec.Secrets[i] = &x
			found++
		}
	}
	if found != 1 {
		return errors.New("native_secret_target")
	}
	return n.update(ctx, s, spec)
}
func (n *nativeFaultHost) observe(ctx context.Context, s *nativeState, r *NativeReceipt) error {
	r.Injected = s.EffectStarted
	r.Uncached = s.Uncached
	r.WriteFailed = s.WriteFailed
	r.Data = s.Data
	r.Volume = s.VolumeIdentity
	if b, e := nativeBoot(); e == nil {
		r.CurrentBoot = b
	}
	if o, reason := n.h.identity(ctx); reason == "ok" {
		r.Observation = &o
	}
	switch s.Scenario {
	case SocketLoss:
		service, e := n.control(ctx)
		if e != nil || !allowedSpec(s, service.Spec) {
			return errors.New("native_control_changed")
		}
		r.CurrentSpec = specHash(service.Spec)
		if r.Observation != nil {
			x, e := n.h.cli.ContainerInspect(ctx, n.h.controlContainer, client.ContainerInspectOptions{})
			if e != nil {
				return e
			}
			source := "/var/run/docker.sock"
			if s.Stage != "restored" && s.Stage != "committed" {
				source = filepath.Join(n.h.g.StateDir, "docker-relay.sock")
			}
			found := false
			for _, m := range x.Container.Mounts {
				found = found || (m.Destination == "/var/run/docker.sock" && m.Type == mount.TypeBind && !m.RW && nativeSameSocket(m.Source, source))
			}
			if !found {
				r.Observation = nil
			} else {
				r.Observation.Mount = hashLab([]byte(source))
			}
		}
		r.Impaired = s.EffectStarted && n.relay != nil && !n.relayAvailable
		r.Restored = (s.Stage == "dependency_restored" || s.Stage == "restored" || s.Stage == "committed") && r.Observation != nil
	case EngineRestart:
		state := nativeUnitActive(ctx, "docker.service")
		r.Impaired = s.EffectStarted && (state == "inactive" || state == "failed" || state == "deactivating") && n.engine(ctx) != nil
		r.Restored = s.EffectStarted && nativeUnitActive(ctx, "docker.service") == "active" && n.engine(ctx) == nil
	case Reboot:
		r.Impaired = s.EffectStarted && r.CurrentBoot != "" && r.CurrentBoot != s.OriginalBoot
		r.Restored = r.Impaired && r.Observation != nil
	case RegistryFailure:
		c, e := n.h.cli.ContainerInspect(ctx, n.h.g.Faults.RegistryContainer, client.ContainerInspectOptions{})
		if e != nil {
			return e
		}
		if c.Container.ID != n.h.g.Faults.RegistryContainer || c.Container.Image != n.h.g.Faults.RegistryConfig || c.Container.State == nil {
			return errors.New("native_registry_changed")
		}
		r.Impaired = !c.Container.State.Running
		r.Restored = c.Container.State.Running && n.registryImage(ctx) == nil
	case IngressLoss:
		t, e := n.target(ctx, s)
		if e != nil || !allowedSpec(s, t.Spec) {
			return errors.New("native_ingress_changed")
		}
		r.CurrentSpec = specHash(t.Spec)
		tasks, e := n.h.cli.TaskList(ctx, client.TaskListOptions{Filters: client.Filters{}.Add("service", t.ID).Add("desired-state", "running")})
		if e != nil {
			return e
		}
		running := 0
		for _, t := range tasks.Items {
			if t.Status.State == swarm.TaskStateRunning {
				running++
			}
		}
		r.Impaired = *t.Spec.Mode.Replicated.Replicas == 0 && running == 0
		r.Restored = specHash(t.Spec) == specHash(s.Before) && uint64(running) == *s.Before.Mode.Replicated.Replicas
	case DiskPressure:
		r.Impaired = s.WriteFailed && s.Pressure != nil && nativePressureExists(n.h.g.Faults.DiskMount, n.h.g.RunID, *s.Pressure)
		r.Restored = s.Pressure != nil && !r.Impaired && (s.Stage == "restored" || s.Stage == "committed")
		if r.Restored {
			v, e := n.control(ctx)
			if e != nil {
				return e
			}
			name, ok := controlVolume(v.Spec)
			if !ok {
				return errors.New("native_volume_invalid")
			}
			path, identity, e := n.volume(ctx, name)
			if e != nil || identity != s.VolumeIdentity {
				return errors.New("native_volume_invalid")
			}
			file := filepath.Join(path, "moduleos.db")
			info, e := os.Lstat(file)
			if e != nil || !info.Mode().IsRegular() {
				return errors.New("native_database_invalid")
			}
			// Same readonly PRAGMA integrity/FK/schema checker used by the
			// restore proof; no SQLite write, checkpoint or process stop.
			schema := n.h.g.Faults.SchemaVersion
			if e = n.offline(ctx, func() error { return operations.CheckOfflineDatabase(file, schema) }); e != nil || ctx.Err() != nil {
				return errors.New("native_database_integrity")
			}
			r.Database = &DatabaseProof{Integrity: "ok", ForeignKeys: 0, Schema: n.h.g.Faults.SchemaVersion}
		}
	case Restore, Rotation:
		t, e := n.control(ctx)
		if e != nil || !allowedSpec(s, t.Spec) {
			return errors.New("native_control_changed")
		}
		r.CurrentSpec = specHash(t.Spec)
		r.Impaired = s.EffectStarted && (s.Scenario == Rotation || s.WriterStopped)
		if r.Observation != nil {
			actual, inspectErr := n.h.cli.ContainerInspect(ctx, n.h.controlContainer, client.ContainerInspectOptions{})
			if inspectErr != nil || actual.Container.Config == nil {
				return errors.New("native_task_unknown")
			}
			matched := false
			if s.Scenario == Restore {
				for _, m := range actual.Container.Mounts {
					if m.Destination == "/var/lib/moduleos" && m.Type == mount.TypeVolume && m.Name == s.VolumeName {
						_, id, e := n.volume(ctx, s.VolumeName)
						matched = e == nil && id == s.VolumeIdentity && s.VolumeName != s.OriginalVolume
					}
				}
			} else {
				// A task carries the immutable secret references; container mount
				// paths alone cannot prove which secret supplied the bytes.
				taskID := actual.Container.Config.Labels["com.docker.swarm.task.id"]
				if taskID == "" || hashLab([]byte(taskID)) != r.Observation.ControlTask {
					return errors.New("native_task_unknown")
				}
				task, e := n.h.cli.TaskInspect(ctx, taskID, client.TaskInspectOptions{})
				if e == nil && task.Task.ID == taskID && task.Task.ServiceID == n.h.g.ControlServiceID && task.Task.Spec.ContainerSpec != nil {
					for _, ref := range task.Task.Spec.ContainerSpec.Secrets {
						matched = matched || (ref.SecretID == s.Secret && ref.File != nil && ref.File.Name == "moduleos_api_key")
					}
				}
			}
			r.Restored = matched && r.Observation.ControlProcess != s.OriginalProcess && specHash(t.Spec) != specHash(s.Before)
		}
	}
	return nil
}

func (n *nativeFaultHost) reverse(ctx context.Context, s *nativeState) error {
	if s.Stage == "committed" || s.Stage == "restored" {
		return nil
	}
	if !n.h.dedicatedHost() {
		return errors.New("native_host_invalid")
	}
	switch s.Scenario {
	case EngineRestart:
		if e := nativeUnitCommand(ctx, "start_engine", s.Run); e != nil {
			return e
		}
		// systemd only queued the start. The watchdogs retry until Docker answers.
		if e := n.engineStarted(ctx); e != nil {
			return e
		}
	case Reboot:
		boot, e := nativeBoot()
		if e != nil {
			return e
		}
		if boot == s.OriginalBoot {
			if e := nativeUnitCommand(ctx, "cancel_reboot", s.Run); e != nil {
				return e
			}
		}
	case RegistryFailure:
		c, e := n.h.cli.ContainerInspect(ctx, n.h.g.Faults.RegistryContainer, client.ContainerInspectOptions{})
		if e != nil || !n.registryOwned(c.Container) {
			return errors.New("native_registry_changed")
		}
		if c.Container.State == nil {
			return errors.New("native_registry_unknown")
		}
		if !c.Container.State.Running {
			if _, e = n.h.cli.ContainerStart(ctx, c.Container.ID, client.ContainerStartOptions{}); e != nil {
				return e
			}
		}
	case DiskPressure:
		// The agent may have stopped between creating the file and recording it.
		if s.Pressure == nil && s.EffectStarted && !nativePressureCleared(n.h.g.Faults.DiskMount, s.Run) {
			return errors.New("native_pressure_unproven")
		}
		if s.Pressure != nil {
			if e := nativePressureRemove(n.h.g.Faults.DiskMount, s.Run, *s.Pressure); e != nil {
				return e
			}
		}
	case SocketLoss:
		if n.relay != nil {
			n.relay.SetAvailable(true)
			n.relayAvailable = true
		}
		if e := n.update(ctx, s, s.Before); e != nil {
			return e
		}
	case IngressLoss, Restore, Rotation:
		if s.Scenario == Restore {
			if _, identity, e := n.volumeIdentity(ctx, s.OriginalVolume); e != nil || identity != n.h.g.NativeHost.DataVolume {
				return errors.New("native_volume_changed")
			}
		}
		if e := n.update(ctx, s, s.Before); e != nil {
			return e
		}
	}
	s.Stage = "restored"
	return n.persist(s)
}

// settle finishes a reversal that will never be committed. Swarm accepts the
// original spec before the outgoing task stops, so recovery must first see the
// original mount in the running task. Then it removes what the aborted case
// left behind. It is repeated by the caller until it succeeds.
func (n *nativeFaultHost) settle(ctx context.Context, s *nativeState) error {
	if s.Scenario != SocketLoss && s.Scenario != Restore && s.Scenario != Rotation {
		return nil
	}
	if _, reason := n.h.identity(ctx); reason != "ok" {
		return errors.New("native_not_settled")
	}
	if specHash(n.h.controlSpec) != specHash(s.Before) {
		return errors.New("native_not_settled")
	}
	x, e := n.h.cli.ContainerInspect(ctx, n.h.controlContainer, client.ContainerInspectOptions{})
	if e != nil || x.Container.Config == nil {
		return errors.New("native_not_settled")
	}
	mounted := func(target string, match func(string, string) bool) bool {
		for _, m := range x.Container.Mounts {
			if m.Destination == target {
				return match(m.Name, m.Source)
			}
		}
		return false
	}
	switch s.Scenario {
	case SocketLoss:
		if !mounted("/var/run/docker.sock", func(_, source string) bool { return nativeSameSocket(source, "/var/run/docker.sock") }) {
			return errors.New("native_not_settled")
		}
		if n.relay != nil {
			n.relay.Close()
			n.relay = nil
		}
		// A killed agent leaves its socket in its private directory.
		path := filepath.Join(n.h.g.StateDir, "docker-relay.sock")
		if info, e := os.Lstat(path); e == nil && info.Mode()&os.ModeSocket != 0 {
			return os.Remove(path)
		}
	case Restore:
		if !mounted("/var/lib/moduleos", func(name, _ string) bool { return name == s.OriginalVolume }) {
			return errors.New("native_not_settled")
		}
		// A recreated volume has the same name. Then the copy may be the only
		// intact database, so it stays.
		if _, identity, e := n.volumeIdentity(ctx, s.OriginalVolume); e != nil || identity != n.h.g.NativeHost.DataVolume {
			return errors.New("native_volume_changed")
		}
		return n.removeRestoreCopy(ctx, s)
	case Rotation:
		task, e := n.h.cli.TaskInspect(ctx, x.Container.Config.Labels["com.docker.swarm.task.id"], client.TaskInspectOptions{})
		if e != nil || task.Task.ServiceID != n.h.g.ControlServiceID || task.Task.Spec.ContainerSpec == nil || !reflect.DeepEqual(task.Task.Spec.ContainerSpec.Secrets, s.Before.TaskTemplate.ContainerSpec.Secrets) {
			return errors.New("native_not_settled")
		}
		return n.removeRotatedSecret(ctx, s)
	}
	return nil
}

// removeRestoreCopy removes the uncommitted copy and the stopped control-plane
// containers that still reference it. Nothing is forced.
func (n *nativeFaultHost) removeRestoreCopy(ctx context.Context, s *nativeState) error {
	if s.VolumeName == "" {
		return nil
	}
	if s.VolumeName != s.Run+"-restore" || s.VolumeName == s.OriginalVolume {
		return errors.New("native_restore_owner")
	}
	if n.offlineBusy() {
		return errors.New("native_io_pending")
	}
	v, e := n.h.cli.VolumeInspect(ctx, s.VolumeName, client.VolumeInspectOptions{})
	if errdefs.IsNotFound(e) {
		return nil
	}
	if e != nil || v.Volume.Name != s.VolumeName || v.Volume.Driver != "local" || !s.owns(v.Volume.Labels) {
		return errors.New("native_restore_owner")
	}
	users, e := n.h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("volume", s.VolumeName)})
	if e != nil {
		return e
	}
	for _, c := range users.Items {
		if c.State == "running" || c.Labels["com.docker.swarm.service.id"] != n.h.g.ControlServiceID {
			return errors.New("native_volume_in_use")
		}
		if _, e = n.h.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{}); e != nil && !errdefs.IsNotFound(e) {
			return e
		}
	}
	_, e = n.h.cli.VolumeRemove(ctx, s.VolumeName, client.VolumeRemoveOptions{})
	return e
}

func (n *nativeFaultHost) removeRotatedSecret(ctx context.Context, s *nativeState) error {
	if s.SecretName == "" {
		return nil
	}
	name := s.Run + "-api-key"
	if s.SecretName != name {
		return errors.New("native_secret_owner")
	}
	v, e := n.h.cli.SecretInspect(ctx, name, client.SecretInspectOptions{})
	if errdefs.IsNotFound(e) {
		return nil
	}
	if e != nil || v.Secret.Spec.Name != name || !s.owns(v.Secret.Spec.Labels) || s.Secret != "" && v.Secret.ID != s.Secret {
		return errors.New("native_secret_owner")
	}
	_, e = n.h.cli.SecretRemove(ctx, v.Secret.ID, client.SecretRemoveOptions{})
	return e
}

func nativeDirectoryHash(ctx context.Context, path string) (string, error) {
	root, e := os.OpenRoot(path)
	if e != nil {
		return "", e
	}
	defer root.Close()
	d, e := root.Open(".")
	if e != nil {
		return "", e
	}
	entries, e := d.ReadDir(33)
	d.Close()
	if e != nil && !errors.Is(e, io.EOF) {
		return "", e
	}
	if len(entries) > 32 {
		return "", errors.New("native_directory_bound")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	parts := []string{}
	for _, entry := range entries {
		info, e := root.Lstat(entry.Name())
		if e != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > 512<<20 {
			return "", errors.New("native_directory_entry")
		}
		f, e := root.Open(entry.Name())
		if e != nil {
			return "", e
		}
		h, e := hashNativeReader(f, contextReader{ctx, f})
		f.Close()
		if e != nil {
			return "", e
		}
		parts = append(parts, entry.Name()+"|"+h)
	}
	return hashLab([]byte(strings.Join(parts, "\n"))), nil
}

// contextReader stops a long read between two blocks.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.reader.Read(p)
}
func hashNativeFile(f *os.File) (string, error) { return hashNativeReader(f, f) }
func hashNativeReader(f *os.File, r io.Reader) (string, error) {
	before, e := f.Stat()
	if e != nil || !before.Mode().IsRegular() || before.Size() > 512<<20 {
		return "", errors.New("native_file_invalid")
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(r, 512<<20+1))
	after, e2 := f.Stat()
	if e != nil || e2 != nil || n != before.Size() || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return "", errors.New("native_file_changed")
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
func nativeSyncDirectory(p string) error {
	d, e := os.Open(p)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}

// The server lock surrounds this method and the normal Moby observations.
func (n *nativeFaultHost) execute(ctx context.Context, req NativeRequest) (r NativeReceipt) {
	start := time.Now()
	g := n.h.g
	r = NativeReceipt{Schema: NativeVersion, Run: g.RunID, Operation: req.Operation, Scenario: req.Scenario, Nonce: req.Nonce, Scope: nativeScope(g), Stage: "refused", Reason: "scope_invalid"}
	r.Collector = n.h.collector
	defer func() {
		r.ElapsedNS = int64(time.Since(start))
		r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(n.key, r.canonical()))
	}()
	if n.closed || !req.valid(g.RunID) || !n.h.dedicatedHost() {
		return
	}
	// After a takeover the previous controller may still be alive. Recovery and
	// the watchdogs only observe and reverse; nothing may start or commit.
	if n.h.recovery && req.Operation != NativeObserve && req.Operation != NativeReverse {
		return
	}
	if req.Operation == NativePreflight {
		if n.preflight(ctx) == nil {
			o, reason := n.h.identity(ctx)
			if reason != "ok" {
				return
			}
			r.Observation = &o
			r.Stage = "ready"
			r.Reason = "ok"
		}
		return
	}
	if req.Operation == NativeFinalize {
		if n.finalize(ctx, &r) == nil {
			r.Stage = "ready"
			r.Reason = "ok"
			r.Restored = true
		}
		return
	}
	if req.Operation == NativePrepare {
		if n.prepare(ctx, req.Scenario, &r) != nil && r.Reason != "owner_mismatch" {
			r.Reason = "journal_invalid"
		}
		return
	}
	s, e := n.state(req.Scenario)
	if e == nil && req.Lease != "" && req.Lease != s.Lease {
		e = errors.New("lease_mismatch")
	}
	if e != nil {
		r.Reason = "journal_invalid"
		return
	}
	r.Lease = s.Lease
	r.OriginalSpec = specHash(s.Before)
	r.OriginalBoot = s.OriginalBoot
	if req.Operation == NativeConfigure || req.Operation == NativeInject {
		if n.engine(ctx) != nil {
			r.Reason = "engine_mismatch"
			return
		}
		if req.Arm == nil || !req.Arm.valid(g, s.Scenario, s.Lease, time.Now()) {
			r.Reason = "guard_invalid"
			return
		}
		s.Arm = req.Arm
		if e = n.persist(s); e != nil {
			r.Reason = "journal_invalid"
			return
		}
		n.armTimer(s)
	}
	switch req.Operation {
	case NativeConfigure:
		e = n.configure(ctx, s)
	case NativeInject:
		e = n.inject(ctx, s)
	case NativeReverse:
		if e = n.reverse(ctx, s); e == nil && n.h.recovery && s.Stage == "restored" {
			e = n.settle(ctx, s)
		}
	case NativeResume:
		if s.Scenario != SocketLoss || !s.EffectStarted || n.relay == nil || s.Stage == "restored" || s.Stage == "committed" {
			e = errors.New("native_scope_invalid")
		} else if s.Stage != "dependency_restored" {
			n.relay.SetAvailable(true)
			n.relayAvailable = true
			s.Stage = "dependency_restored"
			e = n.persist(s)
		}
	case NativeCommit:
		if s.Stage != "committed" {
			if s.expired() {
				e = errors.New("native_lease_expired")
				break
			}
			e = n.observe(ctx, s, &r)
			if e == nil && (!r.Restored || !s.EffectStarted || (s.Scenario == SocketLoss || s.Scenario == EngineRestart) && s.Stage != "restored") {
				e = errors.New("native_not_restored")
			}
			if e == nil && s.expired() {
				e = errors.New("native_lease_expired") // the observation took too long
			}
			if e != nil {
				break
			}
			s.Stage = "committed"
			if e = n.persist(s); e != nil {
				break // the reversal timer stays armed
			}
		}
		// Also for a repeat: the first attempt may have stopped after the rename.
		if s.Scenario == SocketLoss && n.relay != nil {
			n.relay.Close()
			n.relay = nil
		}
		if t := n.timers[s.Scenario]; t != nil {
			t.Stop()
		}
	}
	if e != nil {
		r.Reason = "transport"
		return
	}
	if e = n.observe(ctx, s, &r); e != nil {
		r.Reason = "owner_mismatch"
		return
	}
	r.Stage = s.Stage
	if r.Impaired && s.Stage == "injection_requested" {
		r.Stage = "impaired"
	}
	r.Reason = "ok"
	return
}

func (n *nativeFaultHost) finalize(ctx context.Context, r *NativeReceipt) error {
	if n.engine(ctx) != nil || nativeUnitsReady(ctx) != nil || n.relay != nil {
		return errors.New("native_final_state_invalid")
	}
	onTarget := n.h.g.controllerOnTarget()
	for _, req := range requirements {
		if nativeScenario(req.id) && !omitted(onTarget, req.id) {
			s, e := n.state(req.id)
			if e != nil || s.Stage != "committed" {
				return errors.New("native_case_unfinished")
			}
		}
	}
	c, e := n.control(ctx)
	if e != nil {
		return errors.New("native_final_spec_changed")
	}
	if onTarget {
		// Rotation is the last native case here. The service must still run
		// the exact rotated spec with the new secret, not the one before it.
		rotated, e := n.state(Rotation)
		if e != nil {
			return e
		}
		var check NativeReceipt
		if n.observe(ctx, rotated, &check) != nil || !check.Restored || !rotatedSpec(rotated, c.Spec) {
			return errors.New("native_final_spec_changed")
		}
	} else {
		// Reboot is last and snapshots the successfully rotated/restored control
		// spec. Earlier specs intentionally differ; never "restore" them now.
		last, e := n.state(Reboot)
		if e != nil || specHash(c.Spec) != specHash(last.Before) {
			return errors.New("native_final_spec_changed")
		}
	}
	v, ok := controlVolume(c.Spec)
	if !ok {
		return errors.New("native_final_volume")
	}
	_, id, e := n.volume(ctx, v)
	if e != nil || id != n.activeVolume() {
		return errors.New("native_final_volume")
	}
	disk, e := n.state(DiskPressure)
	if e != nil || disk.Pressure == nil || !nativePressureCleared(n.h.g.Faults.DiskMount, n.h.g.RunID) {
		return errors.New("native_pressure_remaining")
	}
	registry, e := n.state(RegistryFailure)
	if e != nil {
		return e
	}
	var check NativeReceipt
	if n.observe(ctx, registry, &check) != nil || !check.Restored {
		return errors.New("native_registry_remaining")
	}
	ingress, e := n.state(IngressLoss)
	if e != nil {
		return e
	}
	check = NativeReceipt{}
	if n.observe(ctx, ingress, &check) != nil || !check.Restored {
		return errors.New("native_ingress_remaining")
	}
	o, reason := n.h.identity(ctx)
	if reason != "ok" {
		return errors.New("native_final_identity")
	}
	r.Observation = &o
	r.Volume = id
	return nil
}

// expired also holds for a fault without a lease.
func (s *nativeState) expired() bool {
	if s.Arm == nil {
		return true
	}
	expires, e := time.Parse(time.RFC3339Nano, s.Arm.ExpiresUTC)
	return e != nil || !time.Now().Before(expires)
}
func (n *nativeFaultHost) armTimer(s *nativeState) {
	if s.Arm == nil || n.timers[s.Scenario] != nil {
		return
	}
	expires, e := time.Parse(time.RFC3339Nano, s.Arm.ExpiresUTC)
	if e != nil {
		return
	}
	n.watch(s.Scenario, max(0, time.Until(expires)), 2*time.Second)
}

// watch reverses a fault whose lease expired. The Engine can refuse while it is
// restarting, so a failed attempt is repeated until the fault is reversed or the
// agent stops. The caller holds the agent lock.
func (n *nativeFaultHost) watch(id ScenarioID, delay, retry time.Duration) {
	n.timers[id] = time.AfterFunc(delay, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.closed {
			return
		}
		ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
		defer stop()
		state, e := n.state(id)
		if e == nil && state.Stage != "committed" {
			// Nothing else cleans up when no recovery follows.
			if e = n.reverse(ctx, state); e == nil && state.Stage == "restored" {
				e = n.settle(ctx, state)
			}
		}
		if e != nil {
			n.watch(id, retry, min(2*retry, time.Minute))
		}
	})
}
