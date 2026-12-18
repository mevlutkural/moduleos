package genesis

import (
	"context"
	"io"
	"time"
)

const CampaignVersion = "genesis-campaign-v1"
const (
	ControllerFullRehearsal ControllerMode = "full-rehearsal"
	ControllerFastRehearsal ControllerMode = "fast-rehearsal"
	fastSteady                             = 10 * time.Minute
	fastSettle                             = time.Second
)

func (m ControllerMode) Integrated() bool {
	return m == ControllerCampaign || m == ControllerFullRehearsal || m.eventDriven()
}

func fastNext(elapsed int64) time.Duration {
	return (time.Duration(elapsed) + time.Second - 1).Truncate(time.Second) + fastSettle
}

// campaignBursts returns the high-rate read windows. An event-driven run does
// not know its closing window until the last case ends; closing is zero then.
func campaignBursts(mode ControllerMode, closing, duration time.Duration) [][2]time.Duration {
	switch mode {
	case ControllerFastRehearsal, ControllerOneHour:
		bursts := [][2]time.Duration{{0, mode.steadyWindow()}}
		if closing > 0 {
			bursts = append(bursts, [2]time.Duration{closing, duration})
		}
		return bursts
	case ControllerFullRehearsal:
		return [][2]time.Duration{{time.Minute, 11 * time.Minute}, {duration - 11*time.Minute, duration - time.Minute}}
	default:
		return [][2]time.Duration{{time.Hour, time.Hour + 10*time.Minute}, {23 * time.Hour, 23*time.Hour + 10*time.Minute}}
	}
}

// CampaignInputs are private preparation inputs, never emitted. There are no
// caller-supplied "passed" flags. Gates are verified by concrete implementations.
type CampaignInputs struct {
	Guard             LabGuard
	LabBase           string
	LabKey            Credential
	SingleController  bool
	OnHostLanes       bool
	CandidateBundle   string
	CheckpointJournal string
	WitnessBase       string
	WitnessKey        Credential
	RotationKey       Credential
	ProofTrust        string
	RehearsalEvidence string
	RehearsalGuard    string
	RehearsalBundle   string
}

type campaignSlot struct {
	action     ScheduledAction
	originalNS int64
}

// Accelerate only the long quiet gaps, not request/convergence/reversal budgets.
// All real elapsed times and deadlines remain unscaled. The compressed schedule
// is explicit evidence and can never be interpreted as a 24-hour campaign.
func fullCampaignSlots(mode ControllerMode, onTarget bool) ([]campaignSlot, time.Duration) {
	source := CampaignSchedule()
	slots := make([]campaignSlot, 0, len(source))
	var next time.Duration
	for _, a := range source {
		if omitted(onTarget, a.Scenario) {
			continue
		}
		original := a.AtNS
		if mode.eventDriven() {
			a.AtNS = int64(mode.steadyWindow())
			next += time.Duration(a.BudgetNS) + 2*fastSettle
		}
		if mode == ControllerFullRehearsal {
			a.AtNS = int64(next)
			next += time.Duration(a.BudgetNS) + time.Second
		}
		slots = append(slots, campaignSlot{a, original})
	}
	if mode == ControllerFullRehearsal {
		return slots, next
	}
	if mode.eventDriven() {
		return slots, next + 2*mode.steadyWindow()
	}
	return slots, 24 * time.Hour
}

type CampaignReadiness struct {
	Schema        string         `json:"schema"`
	Mode          ControllerMode `json:"mode"`
	End           string         `json:"end"`
	Qualification Outcome        `json:"qualification"`
	MissingHooks  []ScenarioID   `json:"missing_hooks"`
	MissingGates  []GateID       `json:"missing_gates"`
	MissingInputs []string       `json:"missing_inputs"`
}

type CampaignCaseReceipt struct {
	Scenario ScenarioID `json:"scenario"`
	Check    CheckID    `json:"check"`
	Verdict  Verdict    `json:"verdict"`
	Proof    string     `json:"proof"`
}

type CampaignEvent struct {
	Schema           string               `json:"schema"`
	Type             string               `json:"type"`
	RunID            string               `json:"run_id"`
	Sequence         uint64               `json:"sequence"`
	Previous         string               `json:"previous"`
	ElapsedNS        int64                `json:"elapsed_ns"`
	ScheduledNS      int64                `json:"scheduled_ns"`
	OriginalNS       int64                `json:"original_ns"`
	Scenario         ScenarioID           `json:"scenario,omitempty"`
	Lane             ControllerLane       `json:"lane,omitempty"`
	Sample           *ControllerRow       `json:"sample,omitempty"`
	Live             *LiveEvent           `json:"live,omitempty"`
	Receipt          *CampaignCaseReceipt `json:"receipt,omitempty"`
	Replay           *ReplayResult        `json:"replay,omitempty"`
	Fault            *CampaignFault       `json:"fault,omitempty"`
	Native           *NativeReceipt       `json:"native,omitempty"`
	Witness          *WitnessReceipt      `json:"witness,omitempty"`
	State            *StateReceipt        `json:"state,omitempty"`
	Manifest         *CampaignManifest    `json:"manifest,omitempty"`
	API              *APIProof            `json:"api,omitempty"`
	SSE              *SSEProof            `json:"sse,omitempty"`
	Lab              *LabReceipt          `json:"lab,omitempty"`
	Probe            *ProbeProof          `json:"probe,omitempty"`
	Maintenance      *CampaignMaintenance `json:"maintenance,omitempty"`
	Dispatch         *NativeDispatch      `json:"dispatch,omitempty"`
	NativeCapturedNS int64                `json:"native_captured_ns,omitempty"`
	Reason           string               `json:"reason,omitempty"`
	Auth             string               `json:"auth,omitempty"` // must stay last; see authenticateEvidence
}

type CampaignManifest struct {
	Proof         string         `json:"proof,omitempty"`
	Build         ExpectedBuild  `json:"build"`
	Rubric        string         `json:"rubric,omitempty"`
	Mode          ControllerMode `json:"mode"`
	Source        string         `json:"source"`
	Platform      Platform       `json:"platform"`
	Candidate     string         `json:"candidate"`
	Config        string         `json:"config"`
	Scope         string         `json:"scope"`
	AgentPublic   string         `json:"agent_public"`
	WitnessPublic string         `json:"witness_public"`
	DurationNS    int64          `json:"duration_ns"`
	OnHostLanes   bool           `json:"on_host_lanes,omitempty"`
	// Set when controller and witness run on the target; see omittedScenarios.
	ControllerOnTarget bool         `json:"controller_on_target,omitempty"`
	OmittedScenarios   []ScenarioID `json:"omitted_scenarios,omitempty"`
	RequestTimeoutNS   int64        `json:"request_timeout_ns"`
}

type CampaignFault struct {
	Phase  Kind                 `json:"phase"`
	Lab    *LabReceipt          `json:"lab,omitempty"`
	Replay *ReplayReceipt       `json:"replay,omitempty"`
	Path   *CampaignPathWitness `json:"path,omitempty"`
	Native *NativeReceipt       `json:"native,omitempty"`
}

type StateReceipt struct {
	Stage       string      `json:"stage"`
	Application string      `json:"application"`
	ID          string      `json:"id"`
	Project     string      `json:"project"`
	Generation  int64       `json:"generation"`
	Observed    int64       `json:"observed"`
	Replicas    int         `json:"replicas"`
	Image       string      `json:"image"`
	Intent      string      `json:"intent"`
	History     string      `json:"history"`
	Runtime     *LabReceipt `json:"runtime,omitempty"`
}

type CampaignPathWitness struct {
	Stage          string `json:"stage"`
	Unavailable    bool   `json:"unavailable"`
	DirectHealthy  bool   `json:"direct_healthy"`
	ControlProcess string `json:"control_process"`
}

type CampaignResult struct {
	FailedScenario ScenarioID `json:"failed_scenario,omitempty"`
	FailureStage   string     `json:"failure_stage,omitempty"`
	FailureReason  string     `json:"failure_reason,omitempty"`
	CampaignReadiness
	RunID               string       `json:"run_id,omitempty"`
	ElapsedNS           int64        `json:"elapsed_ns"`
	ScheduledDurationNS int64        `json:"scheduled_duration_ns"`
	Events              uint64       `json:"events"`
	CompletedScenarios  []ScenarioID `json:"completed_scenarios"`
	OmittedScenarios    []ScenarioID `json:"omitted_scenarios,omitempty"`
	RecordedFailure     bool         `json:"recorded_failure"`
	Cleanup             Verdict      `json:"cleanup"`
}

// These interfaces are internal. Public entry points construct only the real
// runtime; tests cannot supply adapters or gate booleans through JSON/CLI.
type campaignBackend interface {
	preflight(context.Context) CampaignReadiness
	prepare(context.Context, func(CampaignEvent) error) error
	sample(context.Context, controllerJob) []ControllerRow
	scenario(context.Context, ScheduledAction, func(CampaignEvent) error) ([]CampaignCaseReceipt, error)
	streams(context.Context, func(CampaignEvent) error) func() bool
	cleanup(context.Context, func(CampaignEvent) error) error
	evaluate(context.Context) error
	close()
}

type campaignClock interface {
	now() time.Time
	wait(time.Duration) (<-chan time.Time, func())
}
type realCampaignClock struct{}

func (realCampaignClock) now() time.Time { return time.Now() }
func (realCampaignClock) wait(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(max(0, d))
	return t.C, func() { t.Stop() }
}

// writer remains caller-bounded, like existing controller/observer APIs. CLI
// owns a fresh private regular file and synchronizes before further effects.
func RunCampaign(ctx context.Context, o ControllerOptions, output io.Writer) CampaignResult {
	b := newCampaignRuntime(o)
	defer b.close()
	reader, ok := output.(interface{ CampaignReader() (io.ReadSeeker, error) })
	if !ok {
		return CampaignResult{CampaignReadiness: CampaignReadiness{Schema: CampaignVersion, Mode: o.Mode, End: "preflight_refused", Qualification: NotQualified, MissingInputs: []string{"durable_rereadable_evidence"}}}
	}
	r := runCampaign(ctx, o, b, output, realCampaignClock{})
	if r.End != "campaign_evidence_collected" && r.End != "full_rehearsal_completed" && r.End != "fast_rehearsal_completed" && r.End != "one_hour_completed" {
		return r
	}
	input, e := reader.CampaignReader()
	if e != nil {
		r.End = "evidence_verification_failed"
		return r
	}
	v := VerifyCompleteCampaignEvidence(input, o.Campaign.Guard, o.Mode, o.Campaign.CandidateBundle, o.Campaign.ProofTrust)
	if v.End != "campaign_verified_not_release_approval" && v.End != "full_rehearsal_verified_not_qualified" && v.End != "fast_rehearsal_verified_not_qualified" && v.End != "one_hour_verified_not_release_approval" {
		r.End = "evidence_verification_failed"
		return r
	}
	r.End = v.End
	r.Qualification = v.Qualification
	return r
}

func CampaignPreflight(ctx context.Context, o ControllerOptions) CampaignReadiness {
	b := newCampaignRuntime(o)
	defer b.close()
	return b.preflight(ctx)
}
