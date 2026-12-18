package genesis

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

const LabVersion = "genesis-lab-v1"

type LabAction string

const (
	LabIdentity        LabAction = "identity"
	LabPrepareMarker   LabAction = "prepare_marker"
	LabApplication     LabAction = "application"
	LabRuntimeSnapshot LabAction = "application_snapshot"
	LabMarkerSeed      LabAction = "marker_seed"
	LabMarkerRead      LabAction = "marker_read"
	LabAbsent          LabAction = "application_absent"
	LabForeignCreate   LabAction = "foreign_create"
	LabForeignInspect  LabAction = "foreign_inspect"
	LabForeignRemove   LabAction = "foreign_remove"
	LabNoRuntime       LabAction = "never_materialized"
	LabMarkerCleanup   LabAction = "marker_cleanup"
	LabControlKill     LabAction = "control_kill"
	LabControlTerm     LabAction = "control_terminate"
	LabResources       LabAction = "resources"
	// LabRecover moves the writer lease to a cleanup-only session after the
	// controller died. It is not a known evidence action.
	LabRecover LabAction = "recover"
)

// LabGuard is private root-owned configuration, never an evidence payload.
// Root orchestration pins existing resources; the agent provisions no engine.
type LabGuard struct {
	Schema             string            `json:"schema"`
	RunID              string            `json:"run_id"`
	Platform           Platform          `json:"platform"`
	EngineID           string            `json:"engine_id"`
	ControlServiceID   string            `json:"control_service_id"`
	CandidateReference string            `json:"candidate_reference"`
	CandidateConfig    string            `json:"candidate_config"`
	Source             string            `json:"source"`
	FixtureA           string            `json:"fixture_a"`
	FixtureB           string            `json:"fixture_b"`
	FixtureConfigA     string            `json:"fixture_config_a"`
	FixtureConfigB     string            `json:"fixture_config_b"`
	AppRoot            string            `json:"app_root"`
	StateDir           string            `json:"state_dir"`
	SSEGlobal          int               `json:"sse_global"`
	SSEPerApp          int               `json:"sse_per_app"`
	NativeHost         *LabHostGuard     `json:"native_host,omitempty"`
	Faults             *NativeFaultGuard `json:"faults,omitempty"`
}

type LabHostGuard struct {
	Name       string `json:"name"`
	Machine    string `json:"machine"`
	DataVolume string `json:"data_volume,omitempty"`
}

func (g *LabHostGuard) valid() bool {
	return g != nil && g.Name == "moduleos-genesis-lab" && digest.MatchString(g.Machine) && (g.DataVolume == "" || digest.MatchString(g.DataVolume))
}

func (LabGuard) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "[private_lab_guard]") }

var swarmID = regexp.MustCompile(`^[a-z0-9]{25}$`)
var labSession = regexp.MustCompile(`^[a-f0-9]{32}$`)
var labRun = regexp.MustCompile(`^genesis-[a-f0-9]{16}$`)

func (g LabGuard) validate() bool {
	if g.Faults != nil && !g.Faults.valid(g) {
		return false
	}
	if g.NativeHost != nil && !g.NativeHost.valid() {
		return false
	}
	if g.Schema != LabVersion || !labRun.MatchString(g.RunID) || !revision.MatchString(g.Source) || !swarmID.MatchString(g.ControlServiceID) || len(g.EngineID) < 12 || len(g.EngineID) > 128 || strings.ContainsAny(g.EngineID, " \t\r\n") || (g.Platform != LinuxAMD64 && g.Platform != LinuxARM64) || g.SSEGlobal < 1 || g.SSEGlobal > 64 || g.SSEPerApp < 1 || g.SSEPerApp > g.SSEGlobal {
		return false
	}
	for _, d := range []string{g.CandidateConfig, g.FixtureConfigA, g.FixtureConfigB} {
		if !digest.MatchString(d) {
			return false
		}
	}
	for _, ref := range []string{g.CandidateReference, g.FixtureA, g.FixtureB} {
		if len(ref) > 255 || !pinnedImage.MatchString(ref) || strings.Contains(ref, "//") {
			return false
		}
	}
	if imageDigest(g.FixtureA) == imageDigest(g.FixtureB) || g.FixtureConfigA == g.FixtureConfigB {
		return false
	}
	for _, path := range []string{g.AppRoot, g.StateDir} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || strings.ContainsAny(path, "\x00\n\r") {
			return false
		}
	}
	return !withinPath(g.AppRoot, g.StateDir) && !withinPath(g.StateDir, g.AppRoot)
}
func withinPath(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

type LabRequest struct {
	Schema      string    `json:"schema"`
	RunID       string    `json:"run_id"`
	Session     string    `json:"session"` // fresh controller nonce, not published
	Sequence    uint64    `json:"sequence"`
	Action      LabAction `json:"action"`
	Application string    `json:"application,omitempty"`
	AppID       string    `json:"app_id,omitempty"`
	Generation  int64     `json:"generation,omitempty"`
	Replicas    int       `json:"replicas,omitempty"`
	Image       string    `json:"image,omitempty"` // a or b, never a caller-supplied reference
	// The control process that a signal is meant for. Swarm may replace it first.
	Process string `json:"process,omitempty"`
}

func (r LabRequest) validate(run string) bool {
	if r.Schema != LabVersion || r.RunID != run || !labRun.MatchString(run) || !labSession.MatchString(r.Session) || r.Sequence == 0 || r.Sequence > 200000 {
		return false
	}
	if signal := r.Action == LabControlKill || r.Action == LabControlTerm; signal != digest.MatchString(r.Process) || !signal && r.Process != "" {
		return false
	}
	switch r.Action {
	case LabRuntimeSnapshot:
		return r.Application == run+"-registry" && uuidText.MatchString(r.AppID) && r.Generation >= 1 && r.Replicas == 1 && r.Image == "c"
	case LabIdentity, LabPrepareMarker, LabControlKill, LabControlTerm, LabResources, LabRecover:
		return r.Application == "" && r.AppID == "" && r.Generation == 0 && r.Replicas == 0 && r.Image == ""
	case LabForeignCreate, LabForeignInspect, LabForeignRemove:
		return r.Application == run+"-foreign" && r.AppID == "" && r.Generation == 0 && r.Replicas == 0 && r.Image == ""
	case LabApplication, LabMarkerSeed, LabMarkerRead, LabAbsent, LabNoRuntime, LabMarkerCleanup:
		if !strings.HasPrefix(r.Application, run+"-") || len(r.Application) > 63 || !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(r.Application) || !uuidText.MatchString(r.AppID) || r.Generation < 1 || r.Replicas < 0 || r.Replicas > 2 || (r.Image != "a" && r.Image != "b" && r.Image != "c") {
			return false
		}
		if r.Action == LabMarkerSeed || r.Action == LabMarkerRead || r.Action == LabMarkerCleanup {
			return r.Application == run+"-marker" && r.Replicas == 1
		}
		return true
	}
	return false
}

type LabObservation struct {
	ObservedUTC       string             `json:"observed_utc,omitempty"`
	ControlSignalUTC  string             `json:"control_signal_utc,omitempty"`
	ControlStoppedUTC string             `json:"control_stopped_utc,omitempty"`
	Configuration     string             `json:"configuration,omitempty"`
	Platform          Platform           `json:"platform"`
	Engine            string             `json:"engine"`
	ControlTask       string             `json:"control_task"`
	ControlContainer  string             `json:"control_container"`
	ControlProcess    string             `json:"control_process"`
	Boot              string             `json:"boot"`
	ControlImage      string             `json:"control_image"`
	CandidateManifest string             `json:"candidate_manifest"`
	Source            string             `json:"source"`
	Service           string             `json:"service,omitempty"`
	Task              string             `json:"task,omitempty"`
	Container         string             `json:"container,omitempty"`
	Image             string             `json:"image,omitempty"`
	Generation        int64              `json:"generation"`
	Desired           int                `json:"desired"`
	Running           int                `json:"running"`
	Absent            bool               `json:"absent"`
	Spec              string             `json:"spec,omitempty"`
	Environment       string             `json:"environment,omitempty"`
	Mount             string             `json:"mount,omitempty"`
	Marker            string             `json:"marker,omitempty"`
	MarkerBytes       int                `json:"marker_bytes"`
	SSEGlobal         int                `json:"sse_global"`
	SSEPerApp         int                `json:"sse_per_app"`
	ControlStopped    bool               `json:"control_stopped"`
	ControlExitKnown  bool               `json:"control_exit_known"`
	ControlExitCode   int                `json:"control_exit_code"`
	Resources         *CampaignResources `json:"resources,omitempty"`
}

type LabReceipt struct {
	Collector   string         `json:"collector,omitempty"`
	Target      *LabTarget     `json:"target,omitempty"`
	Schema      string         `json:"schema"`
	RunID       string         `json:"run_id"`
	Sequence    uint64         `json:"sequence"`
	Action      LabAction      `json:"action"`
	Request     string         `json:"request"`
	Status      string         `json:"status"` // observed or invalid, never qualification pass
	Reason      string         `json:"reason"`
	ElapsedNS   int64          `json:"elapsed_ns"`
	Observation LabObservation `json:"observation"`
	Signature   string         `json:"signature,omitempty"`
}

// A sanitized request target binds signed runtime observations to the exact
// application incarnation and generation, without publishing the private RPC.
type LabTarget struct {
	Name       string `json:"name"`
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Replicas   int    `json:"replicas"`
	Image      string `json:"image"`
}
type labEnvelope struct {
	Receipt LabReceipt `json:"receipt"`
	MAC     string     `json:"mac"`
}

func hashLab(data []byte) string {
	h := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(h[:])
}
func labMAC(key string, data []byte) string {
	h := hmac.New(sha256.New, []byte(key))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
func labReason(reason string) bool {
	switch reason {
	case "ok", "guard_invalid", "scope_invalid", "sequence_invalid", "lease_conflict", "journal_invalid", "transport", "deadline", "engine_mismatch", "platform_mismatch", "candidate_mismatch", "owner_mismatch", "resource_missing", "not_converged", "marker_exists", "marker_absent", "marker_mismatch", "fixture_mismatch", "internal":
		return true
	}
	return false
}
func labActionBudget(a LabAction) time.Duration {
	if a == LabControlTerm {
		return 35 * time.Second
	}
	return 15 * time.Second
}
func validLabObservation(o LabObservation) bool {
	for _, value := range []string{o.ObservedUTC, o.ControlSignalUTC, o.ControlStoppedUTC} {
		if value != "" {
			if _, e := time.Parse(time.RFC3339Nano, value); e != nil {
				return false
			}
		}
	}
	if o.ControlStoppedUTC != "" {
		a, e := time.Parse(time.RFC3339Nano, o.ControlSignalUTC)
		b, e2 := time.Parse(time.RFC3339Nano, o.ControlStoppedUTC)
		if e != nil || e2 != nil || b.Before(a) || !o.ControlStopped {
			return false
		}
	}
	if o.Resources != nil && !o.Resources.valid() {
		return false
	}
	if o.ControlExitCode < 0 || o.ControlExitCode > 255 || (o.ControlExitKnown && !o.ControlStopped) {
		return false
	}
	if o.Platform != "" && o.Platform != LinuxAMD64 && o.Platform != LinuxARM64 {
		return false
	}
	for _, d := range []string{o.Configuration, o.Engine, o.ControlTask, o.ControlContainer, o.ControlProcess, o.Boot, o.ControlImage, o.CandidateManifest, o.Service, o.Task, o.Container, o.Image, o.Spec, o.Environment, o.Mount, o.Marker} {
		if d != "" && !digest.MatchString(d) {
			return false
		}
	}
	return (o.Source == "" || revision.MatchString(o.Source)) && o.Generation >= 0 && o.Desired >= 0 && o.Desired <= 2 && o.Running >= 0 && o.Running <= 2 && o.MarkerBytes >= 0 && o.MarkerBytes <= 256 && o.SSEGlobal >= 0 && o.SSEGlobal <= 64 && o.SSEPerApp >= 0 && o.SSEPerApp <= 64
}

// environmentProof hashes an application's environment in any order. It lets the
// verifier compare values that the public API redacts.
func environmentProof(env []string) string {
	sorted := append([]string{}, env...)
	sort.Strings(sorted)
	data, _ := json.Marshal(sorted)
	return hashLab(data)
}

func encodeLabEnvelope(key string, r LabReceipt) labEnvelope {
	data, _ := json.Marshal(r)
	return labEnvelope{r, labMAC(key, data)}
}

func decodeLab(data []byte, target any) error {
	if err := strict(data, target); err != nil {
		return err
	}
	var walk func([]byte, reflect.Type) error
	walk = func(data []byte, typ reflect.Type) error {
		if err := exactFields(data, typ); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil {
			return fmt.Errorf("lab_json_invalid")
		}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() != reflect.Struct {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if value, ok := fields[name]; ok {
				if err := walk(value, ft); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(data, reflect.TypeOf(target).Elem())
}
