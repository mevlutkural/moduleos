package genesis

import "time"

const ControllerVersion = "genesis-controller-draft-v1"

type ControllerMode string
type GateID string
type ControllerLane string

const (
	ControllerPreflight ControllerMode = "preflight"
	ControllerRehearsal ControllerMode = "rehearsal"
	ControllerCampaign  ControllerMode = "campaign"
	ReadLane            ControllerLane = "authenticated_read"
	ProbeLane           ControllerLane = "public_probes"
	MutationLane        ControllerLane = "safe_mutation"
	ScenarioLane        ControllerLane = "scenario"
	SetupLane           ControllerLane = "setup"
	StreamLane          ControllerLane = "sustained_sse"
	ResourceLane        ControllerLane = "resource_samples"
)

type ControllerOptions struct {
	Mode                     ControllerMode
	Disposable               bool
	BaseURL                  string
	TargetPlatform           Platform
	Expected                 ExpectedBuild
	CandidateManifest        string // declared platform manifest; not an image verification
	FixtureImage             string
	Credential               Credential
	Duration, RequestTimeout time.Duration
	Campaign                 *CampaignInputs
}

type ScheduledAction struct {
	Scenario ScenarioID `json:"scenario"`
	AtNS     int64      `json:"at_ns"`
	BudgetNS int64      `json:"budget_ns"`
	Fault    bool       `json:"fault"`
	Checks   []CheckID  `json:"checks"`
}

// CampaignSchedule is an executable, absolute-time order, not a declaration
// that adapters exist. Bind-data checkpoints are coordinated with H2/H20.
func CampaignSchedule() []ScheduledAction {
	checks := RequiredChecks()
	var out []ScheduledAction
	add := func(id ScenarioID, at, budget time.Duration, fault bool, extra ...CheckID) {
		out = append(out, ScheduledAction{id, int64(at), int64(budget), fault, append(append([]CheckID(nil), checks[id]...), extra...)})
	}
	out = append(out, ScheduledAction{BindData, 0, int64(5 * time.Minute), false, []CheckID{MarkerFlushed}})
	add(BaselineEarly, 110*time.Minute, 5*time.Minute, false)
	add(Concurrency, 2*time.Hour, 20*time.Minute, false, MarkerRollout, MarkerRollback)
	add(SSE, 4*time.Hour, 15*time.Minute, false)
	add(SocketLoss, 6*time.Hour, 10*time.Minute, true)
	add(EngineRestart, 8*time.Hour, 10*time.Minute, true)
	add(RegistryFailure, 10*time.Hour, 15*time.Minute, true)
	add(ObserverPath, 10*time.Hour+20*time.Minute, 10*time.Minute, true)
	add(IngressLoss, 10*time.Hour+35*time.Minute, 10*time.Minute, true)
	add(LostResponse, 12*time.Hour, 5*time.Minute, true)
	add(Crash, 12*time.Hour+10*time.Minute, 10*time.Minute, true)
	add(Shutdown, 12*time.Hour+25*time.Minute, 10*time.Minute, false)
	add(DiskPressure, 15*time.Hour, 15*time.Minute, true)
	add(Restore, 17*time.Hour, 15*time.Minute, false)
	add(Rotation, 17*time.Hour+20*time.Minute, 10*time.Minute, false)
	add(Reboot, 20*time.Hour, 15*time.Minute, true, MarkerReboot)
	add(BaselineLate, 24*time.Hour-5*time.Minute, 4*time.Minute, false)
	return out
}

type HookCoverage struct {
	Scenario ScenarioID `json:"scenario"`
	Status   string     `json:"status"` // unwired or api_rehearsal_only
	Checks   []CheckID  `json:"checks"`
}

type ControllerReport struct {
	Schema            string            `json:"schema"`
	Mode              ControllerMode    `json:"mode"`
	Qualification     Outcome           `json:"qualification"`
	End               string            `json:"end"`
	RunID             string            `json:"run_id,omitempty"`
	Expected          ExpectedBuild     `json:"expected"`
	TargetPlatform    Platform          `json:"target_platform,omitempty"`
	CandidateManifest string            `json:"candidate_manifest,omitempty"`
	ElapsedNS         int64             `json:"elapsed_ns"`
	Rows              uint64            `json:"rows"`
	PreparationNS     int64             `json:"preparation_ns"`
	RecordedFailure   bool              `json:"recorded_failure"`
	Hooks             []HookCoverage    `json:"hooks"`
	MissingHooks      []ScenarioID      `json:"missing_hooks"`
	MissingGates      []GateID          `json:"missing_gates"`
	MissingInputs     []string          `json:"missing_inputs,omitempty"`
	Schedule          []ScheduledAction `json:"campaign_schedule"`
	Stats             []LaneTotals      `json:"stats"`
}

type LaneTotals struct {
	Lane      ControllerLane `json:"lane"`
	Scheduled uint64         `json:"scheduled"`
	Completed uint64         `json:"completed"`
	Gaps      uint64         `json:"gaps"`
	Errors    uint64         `json:"errors"`
}

// ControllerReadiness is a complete negative inventory of the currently
// unwired full-campaign boundaries. No caller-supplied boolean enables them.
func ControllerReadiness() ControllerReport {
	r := ControllerReport{Schema: ControllerVersion, Mode: ControllerPreflight, Qualification: NotQualified, End: "preflight_refused", Stats: []LaneTotals{}, Schedule: CampaignSchedule()}
	for _, req := range requirements {
		status := "unwired"
		if req.id == LostResponse {
			status = "api_rehearsal_only"
		}
		r.Hooks = append(r.Hooks, HookCoverage{req.id, status, append([]CheckID(nil), req.checks...)})
		r.MissingHooks = append(r.MissingHooks, req.id)
	}
	r.MissingGates = []GateID{
		"candidate_runtime_image_and_native_smoke", "current_security_sbom_licenses_signatures_provenance",
		"prepared_fixture_a_b_and_runtime_ownership", "independent_fault_reversal_watchdog",
		"external_canary_route_and_runtime_oracles", "host_cpu_rss_fd_disk_db_wal_restart_metrics",
		"numeric_release_rubric_and_steady_window_growth", "recovery_and_convergence_budgets",
		"hourly_independent_checkpoints_and_signatures", "complete_scenario_receipt_bodies",
		"ownership_checked_cleanup", "final_publication_smoke",
	}
	return r
}

type ControllerRow struct {
	HostTiming            *HostLaneReceipt   `json:"host_timing,omitempty"`
	Schema                string             `json:"schema"`
	Type                  string             `json:"type"`
	RunID                 string             `json:"run_id"`
	Manifest              string             `json:"manifest"`
	Phase                 string             `json:"phase"`
	Sequence              uint64             `json:"sequence"`
	Previous              string             `json:"previous"`
	ElapsedNS             int64              `json:"elapsed_ns"`
	ScheduledNS           int64              `json:"scheduled_ns"`
	LatencyNS             int64              `json:"latency_ns"`
	Lane                  ControllerLane     `json:"lane"`
	Scenario              ScenarioID         `json:"scenario,omitempty"`
	Check                 CheckID            `json:"check,omitempty"`
	Probe                 ProbeID            `json:"probe,omitempty"`
	Status                string             `json:"status"`
	HTTP                  int                `json:"http"`
	Count                 uint64             `json:"count"`
	Generation            int64              `json:"generation"`
	ObservedGeneration    int64              `json:"observed_generation"`
	Identity              string             `json:"identity,omitempty"`
	DeploymentID          string             `json:"deployment_id,omitempty"`
	ClientEOF             bool               `json:"client_eof"`
	Resources             *CampaignResources `json:"resources,omitempty"`
	ResourceReceipt       *LabReceipt        `json:"resource_receipt,omitempty"`
	Fixture               string             `json:"fixture,omitempty"`
	Maintenance           *MaintenanceRef    `json:"maintenance,omitempty"`
	Diagnostic            string             `json:"diagnostic,omitempty"`
	MaintenanceCapturedNS int64              `json:"maintenance_captured_ns"`
}

// FaultWindow is controller-owned: timestamps cannot be supplied by hooks.
// Integrated cases and scheduling tests share this non-overlap guard.
type faultWindow struct {
	action                       ScheduledAction
	stage                        int
	injected, impaired, restored time.Duration
}
type faultWindows struct {
	active  *faultWindow
	history []faultWindow
}

func (w *faultWindows) advance(action ScheduledAction, kind Kind, now time.Duration) bool {
	if !action.Fault || now < time.Duration(action.AtNS) || now >= time.Duration(action.AtNS+action.BudgetNS) {
		return false
	}
	switch kind {
	case Injection:
		if w.active != nil {
			return false
		}
		w.active = &faultWindow{action: action, stage: 1, injected: now}
		return true
	case Impairment:
		if w.active == nil || w.active.action.Scenario != action.Scenario || w.active.stage != 1 || now < w.active.injected {
			return false
		}
		w.active.stage = 2
		w.active.impaired = now
		return true
	case Restoration:
		if w.active == nil || w.active.action.Scenario != action.Scenario || w.active.stage != 2 || now < w.active.impaired {
			return false
		}
		w.active.stage = 3
		w.active.restored = now
		w.history = append(w.history, *w.active)
		w.active = nil
		return true
	}
	return false
}
