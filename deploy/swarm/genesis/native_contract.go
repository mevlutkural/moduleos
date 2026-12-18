package genesis

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

const NativeVersion = "genesis-native-fault-v1"

// Private, frozen inputs. No caller command, PID, mount target or runtime
// resource selection is accepted by a fault request.
type NativeFaultGuard struct {
	RegistryContainer   string `json:"registry_container"`
	RegistryName        string `json:"registry_name"`
	RegistryConfig      string `json:"registry_config"`
	RegistryBase        string `json:"registry_base"`
	UncachedImage       string `json:"uncached_image"`
	UncachedConfig      string `json:"uncached_config"`
	IngressService      string `json:"ingress_service"`
	IngressImage        string `json:"ingress_image"`
	CanaryBase          string `json:"canary_base"`
	CanaryHost          string `json:"canary_host"`
	CanaryBody          string `json:"canary_body"`
	IngressBase         string `json:"ingress_base"`
	IngressHost         string `json:"ingress_host"`
	IngressBody         string `json:"ingress_body"`
	DataVolume          string `json:"data_volume"`
	DiskMount           string `json:"disk_mount"`
	DiskMaxBytes        int64  `json:"disk_max_bytes"`
	SchemaVersion       int64  `json:"schema_version"`
	RotationKeyFile     string `json:"rotation_key_file"`
	RotationFingerprint string `json:"rotation_fingerprint"`
	AgentSigningKeyFile string `json:"agent_signing_key_file"`
	AgentPublic         string `json:"agent_public"`
	WitnessPublic       string `json:"witness_public"`
	AgentUnit           string `json:"agent_unit"`
	ControllerOnTarget  bool   `json:"controller_on_target,omitempty"`
}

func (NativeFaultGuard) Format(s fmt.State, _ rune) {
	_, _ = io.WriteString(s, "[private_fault_guard]")
}
func publicKey(s string) (ed25519.PublicKey, bool) {
	b, err := base64.StdEncoding.DecodeString(s)
	return ed25519.PublicKey(b), err == nil && len(b) == ed25519.PublicKeySize
}
func (f NativeFaultGuard) valid(g LabGuard) bool {
	if !g.NativeHost.valid() || g.NativeHost.DataVolume == "" || f.ControllerOnTarget && g.Platform != LinuxAMD64 || !swarmID.MatchString(f.IngressService) || f.IngressService == g.ControlServiceID || len(f.RegistryContainer) != 64 || !lowerHex(f.RegistryContainer) || !controllerName(f.RegistryName) || !digest.MatchString(f.RegistryConfig) || !digest.MatchString(f.UncachedConfig) || !pinnedImage.MatchString(f.UncachedImage) || !pinnedImage.MatchString(f.IngressImage) || f.UncachedConfig == g.FixtureConfigA || f.UncachedConfig == g.FixtureConfigB || imageDigest(f.UncachedImage) == imageDigest(g.FixtureA) || imageDigest(f.UncachedImage) == imageDigest(g.FixtureB) {
		return false
	}
	if _, err := ObserverBase(f.RegistryBase); err != nil {
		return false
	}
	if _, err := ObserverBase(f.CanaryBase); err != nil {
		return false
	}
	if _, err := ObserverBase(f.IngressBase); err != nil {
		return false
	}
	if f.IngressHost == "" || len(f.IngressHost) > 253 || strings.ContainsAny(f.IngressHost, "\x00\r\n /:@") || len(f.IngressBody) == 0 || len(f.IngressBody) > 256 || !strings.Contains(f.IngressBody, g.RunID) {
		return false
	}
	if !controllerName(f.DataVolume) || f.CanaryHost == "" || len(f.CanaryHost) > 253 || strings.ContainsAny(f.CanaryHost, "\x00\r\n /:@") || len(f.CanaryBody) == 0 || len(f.CanaryBody) > 256 || !strings.Contains(f.CanaryBody, g.RunID) || f.DiskMaxBytes < 64<<20 || f.DiskMaxBytes > 512<<20 || f.SchemaVersion < 1 || f.AgentUnit != "moduleos-genesis-agent.service" {
		return false
	}
	for _, p := range []string{f.DiskMount, f.RotationKeyFile, f.AgentSigningKeyFile} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\r\n") {
			return false
		}
	}
	if !withinPath(g.StateDir, f.RotationKeyFile) || !withinPath(g.StateDir, f.AgentSigningKeyFile) || !digest.MatchString(f.RotationFingerprint) || f.AgentPublic == f.WitnessPublic {
		return false
	}
	_, a := publicKey(f.AgentPublic)
	_, b := publicKey(f.WitnessPublic)
	return a && b
}
func controllerName(s string) bool {
	return len(s) > 0 && len(s) <= 128 && !strings.Contains(s, "..") && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_.-") == ""
}
func lowerHex(s string) bool { return s != "" && strings.Trim(s, "0123456789abcdef") == "" }
func labReadOnly(a LabAction) bool {
	switch a {
	case LabIdentity, LabResources, LabApplication, LabRuntimeSnapshot, LabMarkerRead, LabAbsent, LabNoRuntime, LabForeignInspect:
		return true
	}
	return false
}

// labRecoveryAction is everything a cleanup-only session may request.
func labRecoveryAction(a LabAction) bool {
	switch a {
	case LabIdentity, LabAbsent, LabNoRuntime, LabForeignRemove, LabMarkerCleanup:
		return true
	}
	return false
}
func fixtureKind(g LabGuard, image string) string {
	switch imageDigest(image) {
	case imageDigest(g.FixtureA):
		return "a"
	case imageDigest(g.FixtureB):
		return "b"
	}
	if g.Faults != nil && imageDigest(image) == imageDigest(g.Faults.UncachedImage) {
		return "c"
	}
	return ""
}

type NativeOperation string

const (
	NativePreflight NativeOperation = "preflight"
	NativeFinalize  NativeOperation = "finalize"
	NativePrepare   NativeOperation = "prepare"
	NativeConfigure NativeOperation = "configure"
	NativeInject    NativeOperation = "inject"
	NativeObserve   NativeOperation = "observe"
	NativeReverse   NativeOperation = "reverse"
	NativeResume    NativeOperation = "resume_dependency"
	NativeCommit    NativeOperation = "commit"
)

func nativeScenario(id ScenarioID) bool {
	switch id {
	case SocketLoss, EngineRestart, RegistryFailure, IngressLoss, DiskPressure, Restore, Rotation, Reboot:
		return true
	}
	return false
}
func nativeBudget(id ScenarioID) time.Duration {
	for _, a := range CampaignSchedule() {
		if a.Scenario == id {
			return time.Duration(a.BudgetNS)
		}
	}
	return 0
}

type NativeRequest struct {
	Schema    string          `json:"schema"`
	Run       string          `json:"run"`
	Operation NativeOperation `json:"operation"`
	Scenario  ScenarioID      `json:"scenario"`
	Nonce     string          `json:"nonce"`
	Lease     string          `json:"lease,omitempty"`
	Arm       *WitnessArm     `json:"arm,omitempty"`
}

func (r NativeRequest) valid(run string) bool {
	if r.Schema != NativeVersion || r.Run != run || !labRun.MatchString(run) || !labSession.MatchString(r.Nonce) {
		return false
	}
	if r.Operation == NativePreflight || r.Operation == NativeFinalize {
		return r.Scenario == "" && r.Lease == "" && r.Arm == nil
	}
	if !nativeScenario(r.Scenario) {
		return false
	}
	if r.Operation == NativePrepare {
		return r.Lease == "" && r.Arm == nil
	}
	if !digest.MatchString(r.Lease) {
		return false
	}
	switch r.Operation {
	case NativeInject, NativeConfigure:
		return r.Arm != nil
	case NativeObserve, NativeReverse, NativeCommit, NativeResume:
		return r.Arm == nil
	}
	return false
}

// Every field is a fixed observation or an opaque identity. Native paths,
// container IDs, spec bodies, credentials and raw command errors stay private.
type NativeReceipt struct {
	Database     *DatabaseProof  `json:"database,omitempty"`
	Collector    string          `json:"collector,omitempty"`
	Schema       string          `json:"schema"`
	Run          string          `json:"run"`
	Operation    NativeOperation `json:"operation"`
	Scenario     ScenarioID      `json:"scenario"`
	Nonce        string          `json:"nonce"`
	Lease        string          `json:"lease"`
	Scope        string          `json:"scope"`
	Stage        string          `json:"stage"`
	Reason       string          `json:"reason"`
	ElapsedNS    int64           `json:"elapsed_ns"`
	OriginalSpec string          `json:"original_spec"`
	CurrentSpec  string          `json:"current_spec"`
	OriginalBoot string          `json:"original_boot"`
	CurrentBoot  string          `json:"current_boot"`
	Volume       string          `json:"volume"`
	Data         string          `json:"data"`
	Injected     bool            `json:"injected"`
	Impaired     bool            `json:"impaired"`
	Restored     bool            `json:"restored"`
	Uncached     bool            `json:"uncached"`
	WriteFailed  bool            `json:"write_failed"`
	Signature    string          `json:"signature"`
	Observation  *LabObservation `json:"observation,omitempty"`
}

type DatabaseProof struct {
	Integrity   string `json:"integrity"`
	ForeignKeys int    `json:"foreign_keys"`
	Schema      int64  `json:"schema"`
}

func (r NativeReceipt) canonical() []byte { r.Signature = ""; b, _ := json.Marshal(r); return b }
func (r NativeReceipt) verify(key string) bool {
	if !validNativeExtras(r) {
		return false
	}
	if !nativeReceiptOperation(r) {
		return false
	}
	if r.Observation != nil && !validLabObservation(*r.Observation) {
		return false
	}
	p, ok := publicKey(key)
	sig, err := base64.StdEncoding.DecodeString(r.Signature)
	if !ok || err != nil || !ed25519.Verify(p, r.canonical(), sig) || r.Schema != NativeVersion || !labRun.MatchString(r.Run) || !labSession.MatchString(r.Nonce) || !digest.MatchString(r.Scope) || !labReason(r.Reason) || r.ElapsedNS < 0 || r.ElapsedNS > int64(3*time.Minute) {
		return false
	}
	for _, v := range []string{r.Lease, r.OriginalSpec, r.CurrentSpec, r.OriginalBoot, r.CurrentBoot, r.Volume, r.Data} {
		if v != "" && !digest.MatchString(v) {
			return false
		}
	}
	switch r.Stage {
	case "refused", "ready", "prepared", "configured", "injection_requested", "impaired", "dependency_restored", "restored", "committed":
		return true
	}
	return false
}
func validNativeWire(r NativeReceipt) bool {
	if !validNativeExtras(r) {
		return false
	}
	if !nativeReceiptOperation(r) {
		return false
	}
	s, e := base64.StdEncoding.DecodeString(r.Signature)
	if e != nil || len(s) != ed25519.SignatureSize || r.Schema != NativeVersion || !labRun.MatchString(r.Run) || !labSession.MatchString(r.Nonce) || !digest.MatchString(r.Scope) || !labReason(r.Reason) || r.ElapsedNS < 0 || r.ElapsedNS > int64(3*time.Minute) {
		return false
	}
	for _, v := range []string{r.Lease, r.OriginalSpec, r.CurrentSpec, r.OriginalBoot, r.CurrentBoot, r.Volume, r.Data} {
		if v != "" && !digest.MatchString(v) {
			return false
		}
	}
	if r.Observation != nil && !validLabObservation(*r.Observation) {
		return false
	}
	switch r.Stage {
	case "refused", "ready", "prepared", "configured", "injection_requested", "impaired", "dependency_restored", "restored", "committed":
		return true
	}
	return false
}

func validNativeExtras(r NativeReceipt) bool {
	if r.Collector != "" && !digest.MatchString(r.Collector) {
		return false
	}
	return r.Database == nil || (r.Scenario == DiskPressure && r.Database.Integrity == "ok" && r.Database.ForeignKeys == 0 && r.Database.Schema > 0)
}
func nativeReceiptOperation(r NativeReceipt) bool {
	if r.Operation == NativePreflight || r.Operation == NativeFinalize {
		return r.Scenario == "" && r.Lease == ""
	}
	if !nativeScenario(r.Scenario) {
		return false
	}
	switch r.Operation {
	case NativePrepare, NativeConfigure, NativeInject, NativeObserve, NativeReverse, NativeResume, NativeCommit:
		return r.Reason != "ok" || digest.MatchString(r.Lease)
	}
	return false
}
func nativeScope(g LabGuard) string {
	// Bind the entire frozen private profile, not just the candidate. Reusing a
	// key must not make a receipt valid for different volumes, routes or units.
	b, _ := json.Marshal(g)
	return hashLab(b)
}

// The external witness signs a lease before any native effect. An authenticated
// request without this separate, bounded arm cannot inject a fault.
type WitnessArm struct {
	Run        string     `json:"run"`
	Scenario   ScenarioID `json:"scenario"`
	Lease      string     `json:"lease"`
	Scope      string     `json:"scope"`
	IssuedUTC  string     `json:"issued_utc"`
	ExpiresUTC string     `json:"expires_utc"`
	Process    string     `json:"process"`
	Signature  string     `json:"signature"`
}

func (a WitnessArm) canonical() []byte { a.Signature = ""; b, _ := json.Marshal(a); return b }
func (a WitnessArm) valid(g LabGuard, id ScenarioID, lease string, now time.Time) bool {
	if g.Faults == nil || !nativeScenario(id) {
		return false
	}
	p, ok := publicKey(g.Faults.WitnessPublic)
	sig, e := base64.StdEncoding.DecodeString(a.Signature)
	issued, e1 := time.Parse(time.RFC3339Nano, a.IssuedUTC)
	expires, e2 := time.Parse(time.RFC3339Nano, a.ExpiresUTC)
	return ok && e == nil && e1 == nil && e2 == nil && ed25519.Verify(p, a.canonical(), sig) && a.Run == g.RunID && a.Scope == nativeScope(g) && a.Scenario == id && a.Lease == lease && digest.MatchString(a.Process) && issued.Before(now.Add(15*time.Second)) && now.Before(expires) && expires.Sub(issued) == nativeBudget(id)
}
