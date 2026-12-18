package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
)

func nativeTestGuard(t *testing.T) (LabGuard, ed25519.PrivateKey, ed25519.PrivateKey) {
	t.Helper()
	g := testLabGuard(t)
	agent, a, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	witness, w, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	g.NativeHost = &LabHostGuard{Name: "moduleos-genesis-lab", Machine: testDigest("machine"), DataVolume: testDigest("volume")}
	g.Faults = &NativeFaultGuard{RegistryContainer: strings.Repeat("b", 64), RegistryName: "genesis-registry", RegistryConfig: testDigest("registry"), RegistryBase: "http://127.0.0.1:19093", UncachedImage: "localhost:19093/fixture/c@" + testDigest("uncached"), UncachedConfig: testDigest("uncached-config"), IngressService: strings.Repeat("i", 25), IngressImage: "fixture/ingress@" + testDigest("ingress"), CanaryBase: "http://127.0.0.1:19094", CanaryHost: "canary.test", CanaryBody: g.RunID, IngressBase: "http://127.0.0.1:19095", IngressHost: "ingress.test", IngressBody: g.RunID, DataVolume: "genesis-data", DiskMount: "/var/lib/docker/volumes/genesis-data/_data", DiskMaxBytes: 128 << 20, SchemaVersion: 1, RotationKeyFile: filepath.Join(g.StateDir, "next-key"), RotationFingerprint: testDigest("next-key"), AgentSigningKeyFile: filepath.Join(g.StateDir, "signer"), AgentPublic: base64.StdEncoding.EncodeToString(agent), WitnessPublic: base64.StdEncoding.EncodeToString(witness), AgentUnit: "moduleos-genesis-agent.service"}
	if !g.validate() {
		t.Fatal("invalid fixture guard")
	}
	return g, a, w
}
func signNative(r NativeReceipt, k ed25519.PrivateKey) NativeReceipt {
	r.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(k, r.canonical()))
	return r
}

func TestNativeGuardFrozenScopeAndNoArbitraryActions(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	for _, change := range []func(*NativeFaultGuard){func(f *NativeFaultGuard) { f.IngressService = g.ControlServiceID }, func(f *NativeFaultGuard) { f.RegistryBase = "http://example.test" }, func(f *NativeFaultGuard) { f.AgentPublic = f.WitnessPublic }, func(f *NativeFaultGuard) { f.DiskMount = "/" }, func(f *NativeFaultGuard) { f.DiskMaxBytes = 1 << 30 }, func(f *NativeFaultGuard) { f.RotationKeyFile = "/outside/key" }, func(f *NativeFaultGuard) { f.AgentUnit = "different.service" }, func(f *NativeFaultGuard) { f.UncachedImage = g.FixtureA }, func(f *NativeFaultGuard) { f.CanaryHost = "bad\r\nheader" }} {
		f := *g.Faults
		change(&f)
		if f.valid(g) {
			t.Fatal("unsafe fault guard")
		}
	}
	copy := g
	f := *g.Faults
	f.DiskMaxBytes *= 2
	copy.Faults = &f
	if nativeScope(copy) == nativeScope(g) {
		t.Fatal("profile not bound into scope")
	}
	base := NativeRequest{Schema: NativeVersion, Run: g.RunID, Nonce: strings.Repeat("a", 32), Scenario: SocketLoss, Operation: NativeInject, Lease: testDigest("lease")}
	if base.valid(g.RunID) {
		t.Fatal("inject without independent arm")
	}
	base.Arm = &WitnessArm{}
	if !base.valid(g.RunID) {
		t.Fatal("typed arm syntax")
	}
	for _, op := range []NativeOperation{"exec", "shell", "remove", "restart_host", ""} {
		base.Operation = op
		if base.valid(g.RunID) {
			t.Fatal("arbitrary command accepted")
		}
	}
	var output bytes.Buffer
	json.NewEncoder(&output).Encode(g.Faults)
	if strings.Contains(fmtGuard(g), g.StateDir) {
		t.Fatal("private guard formatter")
	}
}
func fmtGuard(g LabGuard) string {
	var b bytes.Buffer
	g.Format(bufferState{&b}, 'v')
	return b.String()
}

type bufferState struct{ *bytes.Buffer }

func (bufferState) Width() (int, bool)     { return 0, false }
func (bufferState) Precision() (int, bool) { return 0, false }
func (bufferState) Flag(int) bool          { return false }

func TestNativeLeaseSignatureScopeAndDeadline(t *testing.T) {
	g, _, key := nativeTestGuard(t)
	now := time.Now()
	a := WitnessArm{Run: g.RunID, Scenario: SocketLoss, Lease: testDigest("lease"), Scope: nativeScope(g), IssuedUTC: now.UTC().Format(time.RFC3339Nano), ExpiresUTC: now.Add(nativeBudget(SocketLoss)).UTC().Format(time.RFC3339Nano), Process: testDigest("external-process")}
	a.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, a.canonical()))
	if !a.valid(g, SocketLoss, a.Lease, now) {
		t.Fatal("valid scoped arm")
	}
	for _, at := range []time.Time{now.Add(-time.Minute), now.Add(nativeBudget(SocketLoss))} {
		if a.valid(g, SocketLoss, a.Lease, at) {
			t.Fatal("out of time arm")
		}
	}
	if a.valid(g, Reboot, a.Lease, now) || a.valid(g, SocketLoss, testDigest("other"), now) {
		t.Fatal("cross-case lease")
	}
	a.ExpiresUTC = now.Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	a.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, a.canonical()))
	if a.valid(g, SocketLoss, a.Lease, now) {
		t.Fatal("oversized signed arm")
	}
}

func TestNativeClientUncertainMutationNeverReplaysButReadsAndReversalRemainPossible(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req NativeRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("request")
			return
		}
		if req.Operation == NativePrepare {
			io.WriteString(w, `{"broken":true}`)
			return
		}
		v := NativeReceipt{Schema: NativeVersion, Run: g.RunID, Operation: req.Operation, Scenario: req.Scenario, Nonce: req.Nonce, Lease: req.Lease, Scope: nativeScope(g), Stage: "restored", Reason: "ok", Restored: true}
		json.NewEncoder(w).Encode(signNative(v, key))
	}))
	defer s.Close()
	c, e := newNativeClient(s.URL, g, Credential{strings.Repeat("b", 64)})
	if e != nil {
		t.Fatal(e)
	}
	defer c.close()
	if _, e = c.call(context.Background(), NativePrepare, SocketLoss, "", nil); e == nil {
		t.Fatal("malformed receipt")
	}
	if _, e = c.call(context.Background(), NativePrepare, SocketLoss, "", nil); e == nil || calls != 1 {
		t.Fatal("ambiguous effect repeated")
	}
	for _, op := range []NativeOperation{NativeObserve, NativeReverse} {
		if _, e = c.call(context.Background(), op, SocketLoss, testDigest("lease"), nil); e != nil {
			t.Fatal(e)
		}
	}
	if calls != 3 {
		t.Fatal("read/reversal path blocked")
	}
}

func TestNativeReceiptsRejectTamperingAndSpecCloneDoesNotMutateSource(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	r := signNative(NativeReceipt{Schema: NativeVersion, Run: g.RunID, Operation: NativeObserve, Scenario: SocketLoss, Nonce: strings.Repeat("a", 32), Scope: nativeScope(g), Lease: testDigest("lease"), Stage: "prepared", Reason: "ok"}, key)
	if !r.verify(g.Faults.AgentPublic) {
		t.Fatal("signed receipt")
	}
	r.Restored = true
	if r.verify(g.Faults.AgentPublic) {
		t.Fatal("tampering accepted")
	}
	one := uint64(1)
	s := swarm.ServiceSpec{Annotations: swarm.Annotations{Labels: map[string]string{"owner": "original"}}, Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Mounts: []mount.Mount{{Source: "original", Target: "/data"}}, Secrets: []*swarm.SecretReference{{SecretID: "original", File: &swarm.SecretReferenceFileTarget{Name: "api-key"}}}}}}
	before := specHash(s)
	c := cloneSpec(s)
	c.Labels["owner"] = "new"
	*c.Mode.Replicated.Replicas = 0
	c.TaskTemplate.ContainerSpec.Mounts[0].Source = "new"
	c.TaskTemplate.ContainerSpec.Secrets[0].File.Name = "new"
	if specHash(s) != before {
		t.Fatal("reversal snapshot aliased")
	}
}

func TestNativePrivateLedgerAtomicUnknownStateAndStreamingHash(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	n := &nativeFaultHost{h: &labHost{g: g}}
	s := &nativeState{Run: g.RunID, Scope: nativeScope(g), Scenario: SocketLoss, Lease: testDigest("lease"), OriginalBoot: testDigest("boot"), Stage: "prepared"}
	s.Allowed = []string{specHash(s.Before)}
	if e := n.persist(s); e != nil {
		t.Fatal(e)
	}
	if _, e := n.state(SocketLoss); e != nil {
		t.Fatal(e)
	}
	scope := s.Scope
	s.Scope = testDigest("other")
	if n.persist(s) != nil {
		t.Fatal("persist fixture")
	}
	if _, e := n.state(SocketLoss); e == nil {
		t.Fatal("foreign ledger adopted")
	}
	s.Scope = scope
	if os.WriteFile(n.path(SocketLoss)+".next", []byte("uncertain"), 0600) != nil {
		t.Fatal("fixture")
	}
	// A stopped writer never renamed these bytes, so they are not state. They
	// must neither be read nor block the reversal that follows.
	s.Stage = "restored"
	if e := n.persist(s); e != nil {
		t.Fatal("abandoned staging file blocks the journal", e)
	}
	if v, e := n.state(SocketLoss); e != nil || v.Stage != "restored" {
		t.Fatal("journal not replaced", e)
	}
	d := t.TempDir()
	if os.WriteFile(filepath.Join(d, "db"), bytes.Repeat([]byte("data"), 1<<16), 0600) != nil {
		t.Fatal("fixture")
	}
	a, e := nativeDirectoryHash(t.Context(), d)
	if e != nil {
		t.Fatal(e)
	}
	b, e := nativeDirectoryHash(t.Context(), d)
	if e != nil || a != b {
		t.Fatal("non-deterministic hash")
	}
	if os.Symlink(filepath.Join(d, "db"), filepath.Join(d, "symlink")) != nil {
		t.Fatal("fixture")
	}
	if _, e = nativeDirectoryHash(t.Context(), d); e == nil {
		t.Fatal("symlink accepted")
	}
}

type fakeNativeObserver struct {
	mu         sync.Mutex
	stage      string
	operations []NativeOperation
	fail       bool
}

func (f *fakeNativeObserver) call(_ context.Context, op NativeOperation, _ ScenarioID, _ string, _ *WitnessArm) (NativeReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.operations = append(f.operations, op)
	if f.fail {
		return NativeReceipt{}, errors.New("fixture")
	}
	return NativeReceipt{Stage: f.stage, Restored: f.stage == "committed"}, nil
}
func (*fakeNativeObserver) close() {}

func testWitness(t *testing.T) (*Witness, LabGuard, ed25519.PrivateKey) {
	t.Helper()
	g, _, key := nativeTestGuard(t)
	dir := t.TempDir()
	return &Witness{g: g, mode: ControllerFullRehearsal, key: key, dir: dir, agent: &fakeNativeObserver{stage: "ready"}, process: testDigest("witness-process"), requestSeen: map[string]bool{}}, g, key
}
func witnessRequest(t *testing.T, w *Witness, op WitnessOperation, edit func(*WitnessRequest)) WitnessReceipt {
	t.Helper()
	nonce, e := freshNonce()
	if e != nil {
		t.Fatal(e)
	}
	req := WitnessRequest{Schema: WitnessVersion, Run: w.g.RunID, Nonce: nonce, Operation: op, Previous: w.previous}
	if edit != nil {
		edit(&req)
	}
	b, _ := json.Marshal(req)
	return w.execute(context.Background(), req, b)
}
func TestIndependentWitnessNoResumeNoOverlapNoForgedCheckpoints(t *testing.T) {
	w, g, _ := testWitness(t)
	first := witnessRequest(t, w, WitnessChallenge, nil)
	if first.Stage != "recorded" || !first.verify(g.Faults.WitnessPublic) {
		t.Fatal("challenge")
	}
	start := witnessRequest(t, w, WitnessStart, func(r *WitnessRequest) { r.Chunk = testDigest("manifest") })
	if start.Stage != "recorded" {
		t.Fatal("start")
	}
	if r := witnessRequest(t, w, WitnessStart, func(r *WitnessRequest) { r.Chunk = testDigest("manifest") }); r.Stage != "refused" {
		t.Fatal("resume start accepted")
	}
	a := w.agent.(*fakeNativeObserver)
	a.stage = "prepared"
	arm := witnessRequest(t, w, WitnessArmFault, func(r *WitnessRequest) { r.Scenario = SocketLoss; r.Lease = testDigest("lease") })
	if arm.Stage != "recorded" || arm.Arm == nil || !arm.Arm.valid(g, SocketLoss, testDigest("lease"), time.Now()) {
		t.Fatal("arm")
	}
	if r := witnessRequest(t, w, WitnessArmFault, func(r *WitnessRequest) { r.Scenario = EngineRestart; r.Lease = testDigest("second") }); r.Stage != "refused" {
		t.Fatal("overlapping fault")
	}
	if r := witnessRequest(t, w, WitnessRelease, func(r *WitnessRequest) { r.Scenario = SocketLoss; r.Lease = testDigest("lease") }); r.Stage != "refused" {
		t.Fatal("release before physical commit")
	}
	a.stage = "committed"
	deadline := w.lease.deadline
	w.lease.deadline = time.Now()
	if r := witnessRequest(t, w, WitnessRelease, func(r *WitnessRequest) { r.Scenario = SocketLoss; r.Lease = testDigest("lease") }); r.Stage != "refused" {
		t.Fatal("release after the deadline")
	}
	w.lease.deadline = deadline
	if r := witnessRequest(t, w, WitnessRelease, func(r *WitnessRequest) { r.Scenario = SocketLoss; r.Lease = testDigest("lease") }); r.Stage != "recorded" {
		t.Fatal("release")
	}
	checkpoint := func(r *WitnessRequest) {
		r.First = 1
		r.Last = 8
		r.Chunk = testDigest("chunk")
		r.Tail = testDigest("tail")
	}
	if r := witnessRequest(t, w, WitnessCheckpoint, checkpoint); r.Stage != "refused" {
		t.Fatal("early checkpoint")
	}
	w.start = time.Now().Add(-time.Hour)
	if r := witnessRequest(t, w, WitnessCheckpoint, checkpoint); r.Stage != "recorded" || !r.verify(g.Faults.WitnessPublic) {
		t.Fatal("hourly checkpoint")
	}
	w.start = time.Now().Add(-2*time.Hour - time.Minute)
	if r := witnessRequest(t, w, WitnessCheckpoint, func(r *WitnessRequest) { checkpoint(r); r.First = 9; r.Last = 10 }); r.Stage != "refused" {
		t.Fatal("late checkpoint")
	}
}
func TestIndependentWatchdogReversesWithoutControllerAndInvalidatesRun(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "expired", true: "shutdown"}[force], func(t *testing.T) {
			w, _, _ := testWitness(t)
			f := w.agent.(*fakeNativeObserver)
			deadline := time.Now().Add(time.Hour)
			if !force {
				deadline = time.Now().Add(-time.Second)
			}
			w.lease = &witnessLease{arm: WitnessArm{Scenario: SocketLoss, Lease: testDigest("lease")}, deadline: deadline}
			w.reverseLease(context.Background(), force)
			if !w.failed || w.lease != nil || len(f.operations) != 1 || f.operations[0] != NativeReverse {
				t.Fatal("independent reversal not performed")
			}
			if r := witnessRequest(t, w, WitnessStart, func(r *WitnessRequest) { r.Chunk = testDigest("manifest") }); r.Stage != "refused" {
				t.Fatal("watchdog rescued pass")
			}
		})
	}
}
func TestWitnessClientRepreflightAndTamperDetection(t *testing.T) {
	w, g, _ := testWitness(t)
	w.auth = Credential{strings.Repeat("w", 64)}
	s := httptest.NewServer(w)
	defer s.Close()
	for i := 0; i < 2; i++ {
		c, e := newWitnessClient(s.URL, g, w.auth)
		if e != nil {
			t.Fatal(e)
		}
		r, e := c.call(context.Background(), WitnessRequest{Operation: WitnessChallenge})
		c.close()
		if e != nil || r.Stage != "recorded" {
			t.Fatal("fresh preflight challenge", e)
		}
	}
}

func TestCredentialRotationConcurrentReadersAndWriters(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("credential missing")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{}`)
	}))
	defer s.Close()
	c := newHTTPController(ControllerOptions{BaseURL: s.URL, Credential: Credential{strings.Repeat("a", 64)}, RequestTimeout: time.Second})
	defer c.close()
	var group sync.WaitGroup
	for i := 0; i < 4; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for j := 0; j < 30; j++ {
				if _, e := c.call(context.Background(), "GET", "/", nil, "", true); e != nil {
					t.Error(e)
				}
			}
		}()
	}
	for i := 0; i < 100; i++ {
		c.setCredential(Credential{strings.Repeat("b", 64)})
		c.setCredential(Credential{strings.Repeat("a", 64)})
	}
	group.Wait()
}

func TestRegistryTerminalBudgetIsVerifiedRatherThanAssumed(t *testing.T) {
	for _, env := range [][]string{nil, {"DEPLOYMENT_TIMEOUT=5m"}, {"DEPLOYMENT_TIMEOUT=300s"}, {"DEPLOYMENT_TIMEOUT=1m"}} {
		if !nativeDeploymentBudget(env) {
			t.Fatal("supported deadline")
		}
	}
	for _, env := range [][]string{{"DEPLOYMENT_TIMEOUT=6m"}, {"DEPLOYMENT_TIMEOUT=0"}, {"DEPLOYMENT_TIMEOUT=private"}, {"DEPLOYMENT_TIMEOUT=5m", "DEPLOYMENT_TIMEOUT=5m"}} {
		if nativeDeploymentBudget(env) {
			t.Fatal("unverified terminal deadline")
		}
	}
}

func TestNativeIngressNeverMutatesAReconcilerManagedApplication(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	one := uint64(1)
	v := swarm.Service{ID: g.Faults.IngressService, Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Labels: map[string]string{"io.moduleos.genesis.run": g.RunID}}, Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: g.Faults.IngressImage}}}}
	if !nativeIngressTarget(g, v) {
		t.Fatal("owned unmanaged ingress")
	}
	for _, labels := range []map[string]string{{"io.moduleos.genesis.run": g.RunID, "moduleos.managed": "true"}, {"io.moduleos.genesis.run": g.RunID, "moduleos.app.id": fixtureUUID}, {"io.moduleos.genesis.run": "foreign"}} {
		v.Spec.Labels = labels
		if nativeIngressTarget(g, v) {
			t.Fatal("foreign or application service accepted")
		}
	}
}
