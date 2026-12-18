package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mevlutkural/moduleos/deploy/swarm/operations"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type campaignHook func(context.Context, func(CampaignEvent) error) ([]CampaignCaseReceipt, error)
type campaignRuntime struct {
	o                 ControllerOptions
	live              *liveCases
	http              *httpController
	lab               *LabClient
	hooks             map[ScenarioID]campaignHook
	readiness         CampaignReadiness
	streamMu          sync.Mutex
	streamCtx         context.Context
	streamStop        context.CancelFunc
	streamDone        func() bool
	streamEmit        func(CampaignEvent) error
	metrics           *campaignMetrics
	cleanupMu         sync.Mutex
	prefixCleanup     scenarioCleanup
	pathRelay         *operations.Relay
	hostLaneRelay     *operations.Relay
	direct            *httpController
	recoveryDeadline  time.Time
	native            *nativeClient
	restorePending    bool // set by the scenario worker, read by cleanup after drain
	witness           *witnessClient
	intentGate        sync.RWMutex
	maintenanceMu     sync.Mutex
	intentMaintenance *MaintenanceRef
	intentIntervals   []intentInterval
	campaignStart     time.Time
	candidate         *VerifiedCandidate
	probeMu           sync.RWMutex
	probeObserver     func(ProbeProof) error
}

func newCampaignRuntime(o ControllerOptions) *campaignRuntime {
	b := &campaignRuntime{o: o, hooks: map[ScenarioID]campaignHook{}}
	b.metrics = newCampaignMetrics(o.Mode, o.Campaign != nil && o.Campaign.Guard.controllerOnTarget())
	b.metrics.canaries = o.Campaign != nil && o.Campaign.Guard.Faults != nil
	b.readiness = CampaignReadiness{Schema: CampaignVersion, Mode: o.Mode, End: "preflight_refused", Qualification: NotQualified, MissingHooks: []ScenarioID{}, MissingGates: []GateID{}, MissingInputs: []string{}}
	// Register only concrete implementations, never caller-provided hook names.
	b.hooks[BindData] = b.bind
	b.hooks[Concurrency] = b.h2
	b.hooks[SSE] = b.sse
	b.hooks[LostResponse] = b.replay
	b.hooks[Crash] = b.crash
	b.hooks[Shutdown] = b.shutdown
	b.hooks[ObserverPath] = b.observerPath
	b.hooks[SocketLoss] = b.socketLoss
	b.hooks[EngineRestart] = b.engineRestart
	b.hooks[RegistryFailure] = b.registryFailure
	b.hooks[IngressLoss] = b.ingressLoss
	b.hooks[DiskPressure] = b.diskPressure
	b.hooks[Restore] = b.offlineRestore
	b.hooks[Rotation] = b.keyRotation
	b.hooks[Reboot] = b.reboot
	b.hooks[BaselineEarly] = func(ctx context.Context, e func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
		return b.baselineFor(ctx, BaselineEarly, e)
	}
	b.hooks[BaselineLate] = func(ctx context.Context, e func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
		return b.baselineFor(ctx, BaselineLate, e)
	}
	return b
}

func (b *campaignRuntime) preflight(ctx context.Context) CampaignReadiness {
	r := b.readiness
	for _, req := range requirements {
		if b.hooks[req.id] == nil {
			r.MissingHooks = append(r.MissingHooks, req.id)
		}
	}
	i := b.o.Campaign
	if i == nil {
		i = &CampaignInputs{}
	}
	if !i.Guard.validate() || !b.o.Disposable || b.o.Expected.Commit != i.Guard.Source || b.o.CandidateManifest != imageDigest(i.Guard.CandidateReference) || b.o.FixtureImage != i.Guard.FixtureA || b.o.TargetPlatform != i.Guard.Platform {
		r.MissingInputs = append(r.MissingInputs, "private_lab_guard")
	}
	if !i.Guard.NativeHost.valid() {
		r.MissingInputs = append(r.MissingInputs, "dedicated_native_host_identity")
	}
	if i.Guard.SSEPerApp < 2 || i.Guard.SSEGlobal < 4 {
		// Shutdown holds two streams of one application beside the two consumers.
		r.MissingInputs = append(r.MissingInputs, "sse_limits_for_shutdown")
	}
	if i.Guard.NativeHost == nil || i.Guard.NativeHost.DataVolume == "" {
		r.MissingInputs = append(r.MissingInputs, "frozen_control_volume_identity")
	}
	if withinPath("/run", i.Guard.StateDir) || withinPath("/tmp", i.Guard.StateDir) || withinPath("/dev/shm", i.Guard.StateDir) {
		r.MissingInputs = append(r.MissingInputs, "persistent_lab_state")
	}
	if b.o.Mode.Integrated() && !placementAllowed(b.o.Mode, i.Guard) || b.o.Mode == ControllerOneHour && !runningPlacement(i.Guard, ControllerUnit) {
		r.MissingInputs = append(r.MissingInputs, "controller_placement")
	}
	if !i.SingleController {
		r.MissingInputs = append(r.MissingInputs, "exclusive_controller")
	}
	if len(i.LabKey.value) < 32 || len(b.o.Credential.value) < 32 || i.LabKey.value == b.o.Credential.value {
		r.MissingInputs = append(r.MissingInputs, "separate_bridge_credential")
	}
	if _, err := ObserverBase(i.LabBase); err != nil {
		r.MissingInputs = append(r.MissingInputs, "loopback_lab_tunnel")
	}
	if _, _, err := (ObserverOptions{BaseURL: b.o.BaseURL, TargetPlatform: b.o.TargetPlatform, Expected: b.o.Expected, Duration: time.Second, Interval: time.Second, RequestTimeout: b.o.RequestTimeout}).validate(); err != nil {
		r.MissingInputs = append(r.MissingInputs, "verified_api_origin_and_build")
	}
	if i.CandidateBundle == "" {
		r.MissingInputs = append(r.MissingInputs, "signed_candidate_bundle")
	}
	var candidate VerifiedCandidate
	proofReady := false
	if v, e := VerifyCandidateBundle(i.CandidateBundle, i.ProofTrust, i.Guard, b.o.Expected, time.Now()); e == nil {
		if self, e := executableProof(); e == nil && self == v.Subject.Tools[toolRole("controller", i.Guard)].Digest {
			candidate = v
			proofReady = true
			b.candidate = &v
		}
	}
	if !proofReady {
		r.MissingGates = append(r.MissingGates, "candidate_runtime_image_and_native_smoke", "current_security_sbom_licenses_signatures_provenance")
	}
	if b.o.Mode == ControllerCampaign && (!proofReady || !verifyPriorRehearsal(*i, candidate)) {
		r.MissingGates = append(r.MissingGates, "verified_same_candidate_full_rehearsal")
	}
	if !verifyCheckpointConfig(*i, b.o.Mode) {
		r.MissingInputs = append(r.MissingInputs, "independent_checkpoint_journal")
	}
	if i.Guard.Faults == nil {
		r.MissingInputs = append(r.MissingInputs, "frozen_native_fault_profile")
	}
	if _, e := ObserverBase(i.WitnessBase); e != nil || len(i.WitnessKey.value) < 32 || i.WitnessKey.value == i.LabKey.value || i.WitnessKey.value == b.o.Credential.value {
		r.MissingInputs = append(r.MissingInputs, "independent_witness_origin_and_credential")
	}
	if i.Guard.Faults == nil || len(i.RotationKey.value) < 32 || i.RotationKey.value == b.o.Credential.value || i.RotationKey.value == i.LabKey.value || i.RotationKey.value == i.WitnessKey.value || hashLab([]byte(i.RotationKey.value)) != i.Guard.Faults.RotationFingerprint {
		r.MissingInputs = append(r.MissingInputs, "separate_frozen_rotation_credential")
	}
	// Real, read-only challenges: no fixture setup, mutation or collection
	// clock is started by these RPCs. Unreachable or unsigned is not ready.
	nativeReady, witnessReady, canaryReady := false, false, false
	if ctx != nil && ctx.Err() == nil && i.Guard.validate() && i.Guard.Faults != nil {
		bounded, stop := context.WithTimeout(ctx, 30*time.Second)
		if c, e := newNativeClient(i.LabBase, i.Guard, i.LabKey); e == nil {
			v, e := c.call(bounded, NativePreflight, "", "", nil)
			nativeReady = e == nil && v.Stage == "ready" && proofReady && v.Collector == candidate.Agent && v.Observation != nil && v.Observation.Configuration == candidate.Configuration
			c.close()
		}
		if c, e := newWitnessClient(i.WitnessBase, i.Guard, i.WitnessKey); e == nil {
			v, e := c.call(bounded, WitnessRequest{Operation: WitnessChallenge})
			witnessReady = e == nil && (b.o.Mode == ControllerPreflight || v.Mode == b.o.Mode) && proofReady && v.Collector == candidate.Witness
			c.close()
		}
		if i.OnHostLanes && proofReady {
			laneBase, err := ObserverBase(i.LabBase)
			if err == nil {
				lane := newHostLaneClient(laneBase, i.Guard, i.LabKey, candidate.Agent)
				probe, cancel := context.WithTimeout(bounded, b.o.RequestTimeout)
				v, _, e := lane.call(probe, hostLaneRequest{Operation: "version"}, Credential{})
				cancel()
				lane.transport.CloseIdleConnections()
				if e != nil || validateProbe(VersionProbe, v.code, "application/json", "", v.body, b.o.Expected) != Healthy {
					r.MissingGates = append(r.MissingGates, "signed_on_host_lane")
				}
			}
		}
		canaryReady = b.canary(bounded, false) == nil && b.canary(bounded, true) == nil
		stop()
	}
	if !nativeReady {
		r.MissingGates = append(r.MissingGates, "native_fault_identity_storage_and_reversal_preflight")
	}
	if !witnessReady {
		r.MissingGates = append(r.MissingGates, "independent_fault_reversal_watchdog", "hourly_independent_checkpoints_and_signatures")
	}
	if !canaryReady {
		r.MissingGates = append(r.MissingGates, "external_canary_route_and_runtime_oracles")
	}
	// Static capability inventory only: actual observations must subsequently
	// satisfy the per-case and complete offline readers. No clock starts here.
	if len(missingSemanticOracles()) > 0 {
		r.MissingGates = append(r.MissingGates, "complete_scenario_receipt_bodies")
	}
	if ctx == nil || ctx.Err() != nil {
		r.MissingInputs = append(r.MissingInputs, "active_controller_context")
	}
	if len(r.MissingHooks)+len(r.MissingGates)+len(r.MissingInputs) == 0 {
		r.End = "ready"
	}
	return r
}

func controllerOwnedName(name, run string) bool {
	return strings.HasPrefix(name, run+"-") && len(name) <= 63 && regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(name)
}

type campaignLiveWriter struct {
	emit  func(CampaignEvent) error
	run   string
	proof *string
}

func (w campaignLiveWriter) Write(data []byte) (int, error) {
	if len(data) > 16384 {
		return 0, liveInvalid("collector")
	}
	var e LiveEvent
	if decodeLab(bytes.TrimSpace(data), &e) != nil || !validCampaignEvent(CampaignEvent{Type: "live", Live: &e}, w.run) {
		return 0, liveInvalid("collector")
	}
	if w.emit(CampaignEvent{Type: "live", Live: &e}) != nil {
		return 0, liveInvalid("collector")
	}
	if w.proof != nil {
		*w.proof = hashLab(append([]byte(*w.proof), data...))
	}
	return len(data), nil
}

func (b *campaignRuntime) prepare(ctx context.Context, emit func(CampaignEvent) error) error {
	i := b.o.Campaign
	if i == nil {
		return liveInvalid("scope")
	}
	lab, err := NewLabClient(i.LabBase, i.Guard.RunID, i.LabKey)
	if err != nil {
		return liveInvalid("collector")
	}
	b.lab = lab
	if i.Guard.Faults != nil {
		lab.readContinuity = true
		lab.expectedAgentPublic = i.Guard.Faults.AgentPublic
		b.native, err = newNativeClient(i.LabBase, i.Guard, i.LabKey)
		if err != nil {
			return liveInvalid("collector")
		}
		b.witness, err = newWitnessClient(i.WitnessBase, i.Guard, i.WitnessKey)
		if err != nil {
			return liveInvalid("collector")
		}
		m := b.manifest()
		if emit(CampaignEvent{Type: "manifest", Manifest: &m}) != nil {
			return liveInvalid("collector")
		}
		w, e := b.witness.call(ctx, WitnessRequest{Operation: WitnessChallenge})
		if e != nil || w.Mode != b.o.Mode || emit(CampaignEvent{Type: "witness", Witness: &w}) != nil {
			return liveInvalid("collector")
		}
	}
	origin, err := ObserverBase(b.o.BaseURL)
	if err != nil {
		return liveInvalid("scope")
	}
	u, _ := url.Parse(origin)
	b.pathRelay, err = operations.NewLoopbackRelay(u.Host)
	if err != nil {
		return liveInvalid("collector")
	}
	b.direct = newHTTPController(b.o)
	proxied := b.o
	proxied.BaseURL = "http://" + b.pathRelay.Address()
	b.http = newHTTPController(proxied)
	b.http.run = i.Guard.RunID
	if i.OnHostLanes {
		if b.candidate == nil {
			return liveInvalid("collector")
		}
		labOrigin, err := ObserverBase(i.LabBase)
		if err != nil {
			return liveInvalid("collector")
		}
		u, _ := url.Parse(labOrigin)
		b.hostLaneRelay, err = operations.NewLoopbackRelay(u.Host)
		if err != nil {
			return liveInvalid("collector")
		}
		b.http.hostLanes = newHostLaneClient("http://"+b.hostLaneRelay.Address(), i.Guard, i.LabKey, b.candidate.Agent)
	}
	proof := ""
	b.live = &liveCases{o: LiveCaseOptions{Guard: i.Guard, Expected: b.o.Expected, APIBase: proxied.BaseURL, LabBase: i.LabBase, APIKey: b.o.Credential, LabKey: i.LabKey, Disposable: true, SingleController: true}, http: b.http, lab: lab, start: time.Now(), checks: []CheckID{}, output: campaignLiveWriter{emit, i.Guard.RunID, &proof}}
	if err = b.live.bootstrap(ctx); err != nil {
		return err
	}
	if b.candidate != nil && b.live.control.Configuration != b.candidate.Configuration {
		return liveInvalid("scope")
	}
	projectID, projectSlug := b.live.projectID, b.live.projectSlug
	defer func() { b.live.projectID, b.live.projectSlug = projectID, projectSlug }()
	for p := 0; p < 4; p++ {
		if p > 0 {
			slug := fmt.Sprintf("%s-p%d", i.Guard.RunID, p)
			r, err := b.http.call(ctx, "GET", "/api/v1/projects/"+slug, nil, "", true)
			if err != nil || r.code != 404 {
				return liveInvalid("scope")
			}
			if err = b.live.intent(slug); err != nil {
				return err
			}
			data, _ := json.Marshal(struct {
				Name string `json:"name"`
				Slug string `json:"slug"`
			}{slug, slug})
			priorUncertain := b.live.uncertain
			b.live.uncertain = true
			r, err = b.http.call(ctx, "POST", "/api/v1/projects", data, "", true)
			var project struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			}
			if err != nil || r.code != 201 || selected(r.body, &project) != nil || !uuidText.MatchString(project.ID) || project.Slug != slug {
				return liveInvalid("collector")
			}
			b.live.projectID, b.live.projectSlug = project.ID, slug
			b.live.projects[slug] = project.ID
			if err = b.live.created(slug, project.ID); err != nil {
				return err
			}
			b.live.uncertain = priorUncertain
		}
		for n := 0; n < 3; n++ {
			a, _, err := b.live.create(ctx, fmt.Sprintf("%sa%d", b.live.projectSlug, n), i.Guard.FixtureA, false)
			if err != nil {
				return err
			}
			owned := &controllerApp{app: a}
			b.http.apps = append(b.http.apps, owned)
			a, _, err = b.live.converged(ctx, a, i.Guard.FixtureA)
			if err != nil {
				return err
			}
			owned.app = a
		}
	}
	// No retained pointer to a preparation-local proof variable.
	b.live.output = io.Discard
	return nil
}
func (b *campaignRuntime) sample(ctx context.Context, j controllerJob) []ControllerRow {
	if j.lane == MutationLane {
		if row, acquired := b.acquireIntent(ctx); !acquired {
			if row.Maintenance == nil && !b.campaignStart.IsZero() {
				row.MaintenanceCapturedNS = int64(time.Since(b.campaignStart))
			}
			return []ControllerRow{*row}
		}
		defer b.intentGate.RUnlock()
	}
	ctx = withObservationCapture(ctx, j.lane, b.annotateTurnoverRow)
	annotate := func(rows []ControllerRow) []ControllerRow {
		for i := range rows {
			rows[i] = capturedObservation(ctx, rows[i])
		}
		return rows
	}
	if j.lane == ResourceLane {
		r, err := b.lab.Do(ctx, LabRequest{Action: LabResources})
		if err != nil {
			row := ControllerRow{Lane: ResourceLane, Status: "invalid"}
			if resourceTemporarilyUnavailable(r, err) {
				row.Status = "unavailable"
			} else if resourceIdentityReason(r.Reason) {
				row.Status, row.Diagnostic = "identity_mismatch", r.Reason
			}
			return annotate([]ControllerRow{row})
		}
		if r.Observation.Resources == nil || r.Observation.Resources.Process != r.Observation.ControlProcess || r.Observation.Resources.Boot != r.Observation.Boot {
			return annotate([]ControllerRow{{Lane: ResourceLane, Status: "invalid"}})
		}
		return annotate([]ControllerRow{{Lane: ResourceLane, Status: "resource_sample", Resources: r.Observation.Resources, ResourceReceipt: &r}})
	}
	var job *hostLaneJob
	if b.http.hostLanes != nil {
		job = &hostLaneJob{at: int64(j.at)}
		ctx = context.WithValue(ctx, hostLaneJobKey{}, job)
	}
	rows := b.http.execute(ctx, j)
	if job != nil && (j.lane == ReadLane || j.lane == MutationLane) && len(rows) == 1 && (rows[0].Status == "healthy" || rows[0].Status == "mutation_accepted") {
		rows[0].HostTiming = job.receipt
	}
	if j.lane != ProbeLane {
		rows = annotate(rows)
	}
	if j.lane == ProbeLane && b.o.Campaign.Guard.Faults != nil {
		rows = append(rows, b.canaryRow(ctx, false), b.canaryRow(ctx, true))
	}
	return rows
}
func (b *campaignRuntime) scenario(ctx context.Context, a ScheduledAction, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	hook := b.hooks[a.Scenario]
	if hook == nil {
		return nil, liveInvalid("scope")
	}
	seed, _ := json.Marshal(struct {
		Run    string          `json:"run"`
		Action ScheduledAction `json:"action"`
	}{b.o.Campaign.Guard.RunID, a})
	proof := hashLab(seed)
	events := 0
	caseStart := time.Now()
	observations := []CampaignEvent{}
	closed := false
	var mu sync.Mutex
	caseEmit := func(e CampaignEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return liveInvalid("collector")
		}
		if events >= 4096 {
			return liveInvalid("collector")
		}
		if e.Scenario == "" {
			e.Scenario = a.Scenario
		}
		if e.Scenario != a.Scenario {
			return liveInvalid("scope")
		}
		e.ElapsedNS = int64(time.Since(caseStart))
		if !b.campaignStart.IsZero() {
			e.ElapsedNS = int64(time.Since(b.campaignStart))
		}
		if emit(e) != nil {
			return liveInvalid("collector")
		}
		payload := campaignProofPayload(e)
		proof = hashLab(append([]byte(proof), payload...))
		events++
		observations = append(observations, e)
		return nil
	}
	observer := func(method, path string, body []byte, tag, key, auth string, r apiResponse) error {
		if p := observePublicProbe("observed", path, r, b.o.Expected); p != nil {
			return caseEmit(CampaignEvent{Type: "probe", Probe: p})
		}
		if r.code == 0 {
			return nil
		}
		p, e := observeAPI(b.o.Campaign.Guard.RunID, method, path, body, tag, key, auth, r)
		if e != nil {
			return e
		}
		if p == nil {
			return nil
		}
		return caseEmit(CampaignEvent{Type: "api", API: p})
	}
	b.http.setObserver(observer)
	defer b.http.setObserver(nil)
	b.direct.setObserver(func(m, p string, body []byte, t, k, a string, r apiResponse) error {
		if v := observePublicProbe("direct", p, r, b.o.Expected); v != nil {
			return caseEmit(CampaignEvent{Type: "probe", Probe: v})
		}
		return nil
	})
	defer b.direct.setObserver(nil)
	b.lab.setObserver(func(p LabReceipt) error { return caseEmit(CampaignEvent{Type: "lab", Lab: &p}) })
	defer b.lab.setObserver(nil)
	b.live.observeStream = func(p SSEProof) error { return caseEmit(CampaignEvent{Type: "sse", SSE: &p}) }
	b.setProbeObserver(func(p ProbeProof) error { return caseEmit(CampaignEvent{Type: "probe", Probe: &p}) })
	defer b.setProbeObserver(nil)
	defer func() { b.live.observeStream = nil }()
	b.live.output = campaignLiveWriter{caseEmit, b.o.Campaign.Guard.RunID, nil}
	defer func() { b.live.output = io.Discard }()
	r, err := hook(ctx, caseEmit)
	b.http.setObserver(nil)
	b.direct.setObserver(nil)
	b.lab.setObserver(nil)
	b.setProbeObserver(nil)
	mu.Lock()
	closed = true
	finalProof := proof
	count := events
	mu.Unlock()
	if err != nil {
		return r, err
	}
	if !digest.MatchString(finalProof) || count == 0 {
		return nil, liveInvalid("collector")
	}
	if b.candidate == nil {
		return nil, liveInvalid("collector")
	}
	if e := verifyCaseSemantics(b.o.Campaign.Guard, a.Scenario, observations, b.candidate.Agent, b.candidate.Witness, b.o.Expected); e != nil {
		return nil, e
	}
	// Bind each required check to the actual complete case transcript. A digest
	// cannot substitute for execution: the concrete hook must return all checks.
	for i := range r {
		r[i].Proof = finalProof
	}
	return r, nil
}
func (b *campaignRuntime) bind(ctx context.Context, _ func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = RuntimeCase
	if err := b.live.runtimeCase(ctx); err != nil {
		return nil, err
	}
	return []CampaignCaseReceipt{{Scenario: BindData, Check: MarkerFlushed, Verdict: Pass}}, nil
}

func (b *campaignRuntime) setProbeObserver(f func(ProbeProof) error) {
	b.probeMu.Lock()
	defer b.probeMu.Unlock()
	b.probeObserver = f
}
func (b *campaignRuntime) emitProbe(p ProbeProof) error {
	b.probeMu.RLock()
	defer b.probeMu.RUnlock()
	if b.probeObserver != nil {
		return b.probeObserver(p)
	}
	return nil
}
func (b *campaignRuntime) h2(ctx context.Context, _ func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	b.live.caseID = H2Case
	if err := b.live.h2(ctx); err != nil {
		return nil, err
	}
	r := []CampaignCaseReceipt{}
	for _, c := range []CheckID{"mutation_ownership_finalization", MarkerRollout, MarkerRollback} {
		r = append(r, CampaignCaseReceipt{Scenario: Concurrency, Check: c, Verdict: Pass})
	}
	return r, nil
}
func (b *campaignRuntime) sse(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	if !b.pauseStreams() {
		return nil, liveInvalid("collector")
	}
	defer b.resumeStreams(nil)
	b.live.caseID = SSECase
	if err := b.live.sse(ctx); err != nil {
		return nil, err
	}
	return []CampaignCaseReceipt{{Scenario: SSE, Check: "sse_limits_cancellation_reuse", Verdict: Pass}}, nil
}
func (b *campaignRuntime) baselineFor(ctx context.Context, id ScenarioID, _ func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	for _, owned := range b.http.apps {
		owned.mutationMu.Lock()
		owned.mu.Lock()
		// Freeze only this application's mutation lane while observing it; a
		// legitimate in-flight scale is not an identity failure. Its original
		// acknowledgement deadline is retained, never restarted by the baseline.
		deadline := time.Now().Add(120 * time.Second)
		if !owned.changed.IsZero() {
			deadline = owned.changed.Add(120 * time.Second)
		}
		observeCtx, stop := context.WithDeadline(ctx, deadline)
		owned.mu.Unlock()
		err := pollReplay(observeCtx, 100*time.Millisecond, func() (bool, error) {
			owned.mu.Lock()
			name := owned.app.Name
			owned.mu.Unlock()
			if observeCtx.Err() != nil {
				return false, liveInvalid("timeout")
			}
			a, _, err := b.http.app(observeCtx, name)
			if err != nil {
				return false, err
			}
			owned.mu.Lock()
			matches := !owned.uncertain && owned.matches(a)
			owned.mu.Unlock()
			if !matches {
				return false, liveFail("runtime_identity")
			}
			if a.DesiredGeneration != a.ObservedGeneration || a.ObservedState != "running" || imageDigest(a.ObservedImage) != imageDigest(b.o.FixtureImage) {
				return false, nil
			}
			if _, err = b.live.labDo(observeCtx, LabRequest{Action: LabApplication, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: a.Replicas, Image: "a"}); err != nil {
				return false, err
			}
			owned.mu.Lock()
			defer owned.mu.Unlock()
			if owned.uncertain || !owned.matches(a) {
				return false, liveFail("runtime_identity")
			}
			owned.changed = time.Time{}
			return true, nil
		})
		stop()
		owned.mutationMu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	proof, err := b.lab.Do(ctx, LabRequest{Action: LabResources})
	if err != nil || proof.Observation.Resources == nil {
		return nil, liveInvalid("collector")
	}
	if err = b.live.event("runtime", Pass, "ok", 200, replayApp{}, "", &proof); err != nil {
		return nil, err
	}
	check := CheckID("early_baseline")
	if id == BaselineLate {
		check = "late_baseline"
	}
	return []CampaignCaseReceipt{{Scenario: id, Check: check, Verdict: Pass}}, nil
}
func (b *campaignRuntime) replay(ctx context.Context, emit func(CampaignEvent) error) ([]CampaignCaseReceipt, error) {
	run := b.o.Campaign.Guard.RunID
	if err := b.live.intent(run + "-replay"); err != nil {
		return nil, err
	}
	result := ReplayLostResponse(ctx, ReplayOptions{observeAPI: b.http.observe, client: b.direct.client, Disposable: true, BaseURL: b.o.BaseURL, TargetPlatform: b.o.TargetPlatform, Expected: b.o.Expected, Credential: b.http.currentCredential(), Image: b.o.FixtureImage, FixtureMarker: run, FixtureRun: run, Timeout: 4 * time.Minute, RequestTimeout: b.o.RequestTimeout, PollInterval: time.Second, Observe: func(phase Kind, r ReplayReceipt) error {
		return emit(CampaignEvent{Type: "fault", Scenario: LostResponse, Fault: &CampaignFault{Phase: phase, Replay: &r}})
	}})
	if uuidText.MatchString(result.AppID) && result.FixtureName == run+"-replay" {
		if b.live.owned == nil {
			b.live.owned = map[string]replayApp{}
		}
		b.live.owned[result.FixtureName] = replayApp{ID: result.AppID, Name: result.FixtureName}
	} else {
		b.live.uncertain = true
	}
	if result.End != "completed" || !result.Converged || len(result.Receipts) != 3 {
		reason := result.Reason
		if reason == "deadline_or_cancelled" {
			reason = "deadline_exceeded"
			if ctx.Err() == context.Canceled {
				reason = "cancelled"
			}
		}
		if !validReplayFailureReason(reason) {
			reason = "collector"
		}
		if emit(CampaignEvent{Type: "failed", Scenario: LostResponse, Reason: reason}) != nil {
			return nil, liveInvalid("collector")
		}
		return nil, liveFail(reason)
	}
	if !validCampaignEvent(CampaignEvent{Type: "replay", Replay: &result}, run) || emit(CampaignEvent{Type: "replay", Scenario: LostResponse, Replay: &result}) != nil {
		return nil, liveInvalid("collector")
	}
	a, _, err := b.http.app(ctx, result.FixtureName)
	if err != nil || a.ID != result.AppID || a.DesiredGeneration != result.GenerationAfter || result.GenerationAfter != result.GenerationBefore+1 || result.HistoryCount != 1 {
		return nil, liveFail("api_identity")
	}
	proof, err := b.live.labDo(ctx, LabRequest{Action: LabApplication, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: 1, Image: "a"})
	if err != nil {
		return nil, err
	}
	if err = b.live.event("replay", Pass, "ok", 202, a, result.DeploymentID, &proof); err != nil {
		return nil, err
	}
	if err = b.live.delete(ctx, a); err != nil {
		return nil, err
	}
	r := []CampaignCaseReceipt{}
	for _, v := range result.Receipts {
		if v.Verdict != Pass {
			return nil, liveFail("effect_count")
		}
		r = append(r, CampaignCaseReceipt{Scenario: LostResponse, Check: v.Check, Verdict: v.Verdict})
	}
	return r, nil
}

func validReplayFailureReason(reason string) bool {
	switch reason {
	case "configuration", "preflight_transport", "preflight_identity_or_readiness", "fixture_exists_or_unknown",
		"fixture_create", "application_read", "application_etag", "application_identity_or_generation",
		"fixture_history_not_empty", "upstream_not_accepted", "downstream_loss_not_proven", "evidence_failed",
		"replay_transport_or_body", "replay_acceptance_mismatch", "history_read", "history_identity_or_duplicate",
		"deployment_terminal_failure", "deployment_status", "deadline_exceeded", "cancelled", "collector":
		return true
	}
	return false
}

func (b *campaignRuntime) streams(ctx context.Context, emit func(CampaignEvent) error) func() bool {
	b.streamMu.Lock()
	b.streamCtx = ctx
	b.streamEmit = emit
	b.streamMu.Unlock()
	b.resumeStreams(nil)
	return b.pauseStreams
}
func (b *campaignRuntime) resumeStreams(emit func(CampaignEvent) error) {
	b.streamMu.Lock()
	defer b.streamMu.Unlock()
	if b.streamCtx == nil || b.streamCtx.Err() != nil || b.streamStop != nil {
		return
	}
	if emit == nil {
		emit = b.streamEmit
	}
	if emit == nil {
		return
	}
	ctx, cancel := context.WithCancel(b.streamCtx)
	b.streamStop = cancel
	b.streamDone = b.http.streamsMode(ctx, func(r ControllerRow) error {
		r = b.annotateTurnoverRow(r)
		return emit(CampaignEvent{Type: "sample", Sample: &r})
	}, false)
}
func (b *campaignRuntime) pauseStreams() bool {
	b.streamMu.Lock()
	defer b.streamMu.Unlock()
	if b.streamStop == nil {
		return true
	}
	b.streamStop()
	ok := b.streamDone()
	b.streamStop = nil
	b.streamDone = nil
	return ok
}
func (b *campaignRuntime) cleanup(ctx context.Context, record func(CampaignEvent) error) error {
	if b.live == nil {
		return nil
	}
	// The sink keeps a failed write, so such a run can never pass. A full disk
	// must not also stop the removal of resources that this run owns.
	emit := func(e CampaignEvent) error {
		_ = record(e)
		return nil
	}
	if !b.pauseStreams() {
		return liveInvalid("collector")
	}
	if b.restorePending {
		// Reversal can return before the original writer is serving. A DELETE
		// sent to the outgoing writer would only affect the abandoned copy.
		return liveInvalid("restore_uncommitted")
	}
	// Scenario observers are deliberately detached at each case boundary.
	// Cleanup must collect its own actual deletion/404/absence observations;
	// otherwise a final cleanup summary could not be verified offline.
	b.http.setObserver(b.recordAPI(emit))
	defer b.http.setObserver(nil)
	b.lab.setObserver(func(p LabReceipt) error { return emit(CampaignEvent{Type: "lab", Lab: &p}) })
	defer b.lab.setObserver(nil)
	proof := ""
	b.live.output = campaignLiveWriter{emit, b.o.Campaign.Guard.RunID, &proof}
	defer func() { b.live.output = io.Discard }()
	failed := b.live.uncertain
	if b.native != nil {
		r, e := b.native.call(ctx, NativeFinalize, "", "", nil)
		if e != nil || !r.Restored || r.Stage != "ready" || emit(CampaignEvent{Type: "native", Native: &r}) != nil {
			failed = true
		}
	}
	if b.live.foreignPrepared {
		err := b.live.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
			r, err := b.lab.Do(ctx, LabRequest{Action: LabForeignRemove, Application: b.o.Campaign.Guard.RunID + "-foreign"})
			if err != nil {
				if r.Reason == "not_converged" {
					return false, nil
				}
				return false, liveLabFailure(r)
			}
			return r.Observation.Absent, nil
		})
		if err != nil {
			failed = true
		} else {
			b.live.foreignPrepared = false
		}
	}
	names := make([]string, 0, len(b.live.owned))
	for name := range b.live.owned {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return liveInvalid("timeout")
		}
		a := b.live.owned[name]
		if err := b.live.delete(ctx, a); err != nil {
			failed = true
		}
	}
	if len(b.live.owned) != 0 {
		failed = true
	}
	if b.live.markerPrepared && b.live.marker.ID == "" {
		// No witnessed application UUID: preserve the ledger and directories for
		// scoped investigation rather than inventing ownership to remove them.
		failed = true
	}
	if _, exists := b.live.owned[b.live.marker.Name]; exists && b.live.markerPrepared {
		failed = true // an application that may still exist keeps its data
	} else if b.live.markerPrepared && b.live.marker.ID != "" {
		r, err := b.lab.Do(ctx, LabRequest{Action: LabMarkerCleanup, Application: b.live.marker.Name, AppID: b.live.marker.ID, Generation: max(1, b.live.marker.DesiredGeneration), Replicas: 1, Image: "a"})
		if err != nil || !r.Observation.Absent {
			failed = true
		} else {
			b.live.markerPrepared = false
		}
	}
	if len(b.live.owned) != 0 || b.live.markerPrepared {
		return liveInvalid("collector")
	}
	projects := make([]string, 0, len(b.live.projects))
	for slug := range b.live.projects {
		projects = append(projects, slug)
	}
	sort.Strings(projects)
	for _, slug := range projects {
		r, err := b.http.call(ctx, "GET", "/api/v1/projects/"+slug, nil, "", true)
		var p struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		}
		if err != nil || r.code != 200 || selected(r.body, &p) != nil || p.ID != b.live.projects[slug] || p.Slug != slug {
			return liveFail("api_identity")
		}
		r, err = b.http.call(ctx, "DELETE", "/api/v1/projects/"+slug, nil, "", true)
		if err != nil || r.code != 202 {
			return liveInvalid("collector")
		}
		if err = b.live.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
			r, err := b.http.call(ctx, "GET", "/api/v1/projects/"+slug, nil, "", true)
			if err != nil {
				return false, liveInvalid("collector")
			}
			return r.code == 404, nil
		}); err != nil {
			return err
		}
		delete(b.live.projects, slug)
	}
	if failed {
		return liveInvalid("collector") // an earlier step, such as the native finalization
	}
	return nil
}
func (b *campaignRuntime) evaluate(ctx context.Context) error {
	// The last observations belong to the evidence like those before them.
	if b.http != nil && b.streamEmit != nil {
		b.http.setObserver(b.recordAPI(b.streamEmit))
		defer b.http.setObserver(nil)
	}
	if err := b.scalesConverged(ctx); err != nil {
		return err
	}
	return b.metrics.evaluate()
}

// scalesConverged observes every scale that is still open, within the deadline
// of its own acknowledgement. The end of the collection and a mutation freeze
// wait for it, so neither can extend or hide that deadline.
func (b *campaignRuntime) scalesConverged(ctx context.Context) error {
	if b.http == nil {
		return nil
	}
	// At the same time: each scale has its own deadline.
	results := make([]error, len(b.http.apps))
	var wg sync.WaitGroup
	for i, owned := range b.http.apps {
		wg.Go(func() { results[i] = b.scaleConverged(ctx, owned) })
	}
	wg.Wait()
	for _, err := range results {
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *campaignRuntime) scaleConverged(ctx context.Context, owned *controllerApp) error {
	if lockReadState(ctx, &owned.mutationMu) != nil {
		return errors.New("campaign_scale_convergence_failed")
	}
	defer owned.mutationMu.Unlock()
	owned.mu.Lock()
	app, changed, uncertain := owned.app, owned.changed, owned.uncertain
	owned.mu.Unlock()
	if uncertain {
		return errors.New("campaign_scale_unknown")
	}
	if changed.IsZero() {
		return nil
	}
	ctx, stop := context.WithDeadline(ctx, changed.Add(scaleDeadline))
	defer stop()
	err := pollReplay(ctx, 500*time.Millisecond, func() (bool, error) {
		now, _, err := b.http.app(ctx, app.Name)
		if err != nil {
			return false, nil // the deadline bounds the retries
		}
		if !(&controllerApp{app: app}).matches(now) {
			return false, errors.New("identity_mismatch")
		}
		return now.ObservedGeneration == now.DesiredGeneration && now.ObservedState == "running" && imageDigest(now.ObservedImage) == imageDigest(b.o.FixtureImage), nil
	})
	if err != nil || readSlotError(ctx) != nil {
		return errors.New("campaign_scale_convergence_failed")
	}
	owned.mu.Lock()
	owned.changed = time.Time{}
	owned.mu.Unlock()
	return nil
}

func (b *campaignRuntime) scalesOpen() bool {
	if b.http == nil {
		return false
	}
	for _, owned := range b.http.apps {
		owned.mu.Lock()
		open := !owned.changed.IsZero()
		owned.mu.Unlock()
		if open {
			return true
		}
	}
	return false
}
func (b *campaignRuntime) observe(e CampaignEvent) {
	b.metrics.observe(e)
	b.cleanupMu.Lock()
	defer b.cleanupMu.Unlock()
	b.prefixCleanup.observe(e, b.o.Campaign.Guard.RunID)
}
func (b *campaignRuntime) progress(elapsed int64) CampaignProgress {
	p := b.metrics.progress(elapsed)
	b.cleanupMu.Lock()
	defer b.cleanupMu.Unlock()
	if p.Irrecoverable == "" && b.prefixCleanup.firstViolation != 0 {
		p.Irrecoverable = "scenario_cleanup_facts_incomplete"
	}
	return p
}
func (b *campaignRuntime) close() {
	if b.native != nil {
		b.native.close()
	}
	if b.witness != nil {
		b.witness.close()
	}
	b.pauseStreams()
	if b.lab != nil {
		b.lab.Close()
	}
	if b.http != nil {
		b.http.close()
	}
	if b.direct != nil {
		b.direct.close()
	}
	if b.pathRelay != nil {
		b.pathRelay.Close()
	}
	if b.hostLaneRelay != nil {
		b.hostLaneRelay.Close()
		b.http.hostLanes.transport.CloseIdleConnections()
	}
}
