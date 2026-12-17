// Package genesis provides a partial offline evidence contract and a bounded
// loopback HTTP rehearsal observer. Neither authorizes qualification or release.
package genesis

import "time"

const Version = "genesis-evidence-v1"

type ScenarioID string
type CheckID string
type Kind string
type Verdict string
type Outcome string
type Platform string

const (
	LinuxAMD64 Platform = "linux/amd64"
	LinuxARM64 Platform = "linux/arm64"
)

const (
	RunStarted       Kind    = "run_started"
	ScenarioStarted  Kind    = "scenario_started"
	Injection        Kind    = "injection_witnessed"
	Impairment       Kind    = "impairment_witnessed"
	Restoration      Kind    = "restoration_witnessed"
	Assertion        Kind    = "assertion"
	ScenarioFinished Kind    = "scenario_finished"
	Cleanup          Kind    = "cleanup_finished"
	RunFinished      Kind    = "run_finished"
	Pass             Verdict = "pass"
	Fail             Verdict = "fail"
	Invalid          Verdict = "invalid"
	NotQualified     Outcome = "not_qualified"
	Failed           Outcome = "failed"
	InvalidEvidence  Outcome = "invalid"
)

const (
	BaselineEarly   ScenarioID = "baseline_early"
	BaselineLate    ScenarioID = "baseline_late"
	Concurrency     ScenarioID = "concurrency"
	SSE             ScenarioID = "sse"
	SocketLoss      ScenarioID = "socket_loss"
	EngineRestart   ScenarioID = "engine_restart"
	RegistryFailure ScenarioID = "registry_terminal_recovery"
	ObserverPath    ScenarioID = "observer_path"
	IngressLoss     ScenarioID = "ingress_loss"
	LostResponse    ScenarioID = "accepted_response_lost_replay"
	Crash           ScenarioID = "control_plane_crash"
	Shutdown        ScenarioID = "graceful_shutdown"
	DiskPressure    ScenarioID = "disk_write_failure"
	Restore         ScenarioID = "offline_restore"
	Rotation        ScenarioID = "key_rotation"
	Reboot          ScenarioID = "target_reboot"
	BindData        ScenarioID = "application_bind_data"
)

// Special checks retain the three explicitly agreed additions as separate
// identities, rather than hiding them behind a generic scenario success row.
const (
	UpstreamAccepted    CheckID = "upstream_acceptance_receipt"
	ClientLostResponse  CheckID = "client_transport_failure"
	ReplaySingleEffect  CheckID = "accepted_replay_single_effect"
	UncachedUnavailable CheckID = "uncached_image_unavailable"
	TerminalFailure     CheckID = "terminal_deployment_failed"
	TerminalReplay      CheckID = "terminal_replay_no_new_effect"
	FreshRecovery       CheckID = "fresh_command_recovery"
	MarkerFlushed       CheckID = "bind_marker_initial_flush"
	MarkerRollout       CheckID = "bind_marker_after_replacement"
	MarkerRollback      CheckID = "bind_marker_after_rollback"
	MarkerReboot        CheckID = "bind_marker_after_reboot"
)

type requirement struct {
	id     ScenarioID
	fault  bool
	checks []CheckID
}

// Order is stable for consumers and tests; this is coverage, not the scheduler.
var requirements = []requirement{
	{BaselineEarly, false, []CheckID{"early_baseline"}},
	{BaselineLate, false, []CheckID{"late_baseline"}},
	{Concurrency, false, []CheckID{"mutation_ownership_finalization"}},
	{SSE, false, []CheckID{"sse_limits_cancellation_reuse"}},
	{SocketLoss, true, []CheckID{"same_process_socket_recovery"}},
	{EngineRestart, true, []CheckID{"engine_state_recovery"}},
	{RegistryFailure, true, []CheckID{UncachedUnavailable, TerminalFailure, TerminalReplay, FreshRecovery}},
	{ObserverPath, true, []CheckID{"observer_path_recovery"}},
	{IngressLoss, true, []CheckID{"ingress_recovery_canary"}},
	{LostResponse, true, []CheckID{UpstreamAccepted, ClientLostResponse, ReplaySingleEffect}},
	{Crash, true, []CheckID{"acknowledged_intent_survived"}},
	{Shutdown, false, []CheckID{"graceful_active_stream_shutdown"}},
	{DiskPressure, true, []CheckID{"write_failure_acknowledged_state"}},
	{Restore, false, []CheckID{"distinct_volume_integrity_identity"}},
	{Rotation, false, []CheckID{"new_key_accepted_old_rejected"}},
	{Reboot, true, []CheckID{"guest_reboot_identity_recovery"}},
	{BindData, false, []CheckID{MarkerFlushed, MarkerRollout, MarkerRollback, MarkerReboot}},
}

// RequiredChecks returns a detached inventory for future producers/readers.
// A caller cannot weaken the verifier's mandatory inventory by mutating it.
func RequiredChecks() map[ScenarioID][]CheckID {
	result := make(map[ScenarioID][]CheckID, len(requirements))
	for _, req := range requirements {
		result[req.id] = append([]CheckID(nil), req.checks...)
	}
	return result
}

// ExternalProof is only a declared reference. No signature, timestamp service,
// hourly checkpoint chain or receipt body is cryptographically verified here.
type ExternalProof struct {
	Kind   string `json:"kind"` // signature or checkpoint
	Digest string `json:"digest"`
}

type Manifest struct {
	Version           string          `json:"version"`
	RunID             string          `json:"run_id"`
	Source            string          `json:"source"` // full lowercase Git SHA
	TargetPlatform    Platform        `json:"target_platform"`
	CandidateManifest string          `json:"candidate_manifest"` // exact platform-specific sha256 manifest digest, not an OCI index
	FixtureA          string          `json:"fixture_a"`
	FixtureB          string          `json:"fixture_b"`
	Harness           string          `json:"harness"`
	Rubric            string          `json:"rubric"`
	Environment       string          `json:"environment"`
	Workload          string          `json:"workload"`
	StartedUTC        string          `json:"started_utc"`
	Seed              uint64          `json:"seed"`
	ExternalProofs    []ExternalProof `json:"external_proofs,omitempty"`
}

type Event struct {
	Sequence  uint64     `json:"sequence"`
	RunID     string     `json:"run_id"`
	Manifest  string     `json:"manifest"`   // SHA256 of the exact manifest input bytes
	ElapsedNS int64      `json:"elapsed_ns"` // declared external-controller monotonic clock
	Kind      Kind       `json:"kind"`
	Scenario  ScenarioID `json:"scenario,omitempty"`
	Check     CheckID    `json:"check,omitempty"`
	Verdict   Verdict    `json:"verdict,omitempty"`
	Evidence  string     `json:"evidence,omitempty"` // sanitized receipt/assertion digest
}

const MinimumDurationNS = int64(24 * time.Hour)

// Result has deliberately no success/qualification-pass state. Even a fully
// covered synthetic contract is NotQualified. Failures do not echo input.
type Result struct {
	Outcome                  Outcome  `json:"outcome"`
	Reason                   string   `json:"reason"`
	Source                   string   `json:"source,omitempty"`
	TargetPlatform           Platform `json:"target_platform,omitempty"`
	CandidateManifest        string   `json:"candidate_manifest,omitempty"`
	Manifest                 string   `json:"manifest,omitempty"`
	ContractValid            bool     `json:"contract_valid"`
	RecordedFailure          bool     `json:"recorded_failure"`
	DurationNS               int64    `json:"duration_ns"`
	Assertions               int      `json:"assertions"`
	UnverifiedExternalProofs int      `json:"unverified_external_proofs"`
	MissingGates             []string `json:"missing_gates"`
}

func unresolved() []string {
	return []string{"real_continuous_observation", "receipt_body_and_artifact_hashes", "scenario_timing_and_runtime_oracles",
		"sample_coverage_and_gaps", "availability_latency_and_convergence", "recovery_budgets", "resource_stability",
		"independent_signatures_and_hourly_checkpoints", "candidate_build_and_native_smoke", "current_security",
		"sbom_licenses_signatures_provenance", "full_harness_and_disposable_rehearsal", "release_publication_smoke"}
}
