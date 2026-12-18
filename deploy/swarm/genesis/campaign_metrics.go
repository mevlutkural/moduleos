package genesis

import (
	"errors"
	"sort"
	"sync"
	"time"
)

type campaignMetricSample struct {
	lane                 ControllerLane
	probe                ProbeID
	at, elapsed, latency int64
	status               string
	resource             *CampaignResources
	maintenance          *MaintenanceRef
	captured             int64
}
type campaignMetricKey struct {
	lane  ControllerLane
	probe ProbeID
	at    int64
}
type campaignImpairment struct {
	scenario        ScenarioID
	from, to        int64
	recovered       int64
	closed, command int64
}
type campaignScale struct{ generation, accepted int64 }
type campaignScaleKey struct {
	application string
	generation  int64
}
type campaignMetrics struct {
	mu                            sync.Mutex
	duration                      time.Duration
	mode                          ControllerMode
	gaps                          int
	caseStart                     int64
	caseOpen                      bool
	lastCaseEnd                   int64
	closing                       bool // the closing window is announced
	bursts                        [][2]time.Duration
	seen                          map[campaignMetricKey]bool
	samples                       []campaignMetricSample
	faults                        []campaignImpairment
	active                        *campaignImpairment
	started, invalid, hardFailure bool
	planned                       map[string]string
	baseBoot                      string
	intents                       map[ScenarioID]int64
	injections                    map[ScenarioID]int64
	streams                       []campaignMetricSample
	streamIDs                     map[string]int64 // elapsed time of the last frame
	streamGaps                    [][2]int64
	streamCase                    [2]int64 // closes both streams by design
	caseIdentity                  map[ScenarioID]LabObservation
	canaries                      bool
	maintenance                   map[MaintenanceRef]*maintenanceWindow
	prepared                      map[ScenarioID]*NativeReceipt
	committed                     map[ScenarioID]bool
	reboot                        *metricReboot
	dispatches                    map[nativeDispatchKey]int64
	dispatchReceipts              map[nativeDispatchKey]bool
	requestTimeout                time.Duration
	nativeBootReceipts            map[string]bool
	scales                        map[string]campaignScale // accepted, not yet observed
	scaleHidden                   bool                     // a later scale replaced an open one
	reconciled                    map[campaignScaleKey]int64
}

func newCampaignMetrics(mode ControllerMode, onTarget bool) *campaignMetrics {
	_, duration := fullCampaignSlots(mode, onTarget)
	m := &campaignMetrics{mode: mode, duration: duration, seen: map[campaignMetricKey]bool{}, planned: map[string]string{}, intents: map[ScenarioID]int64{}, streamIDs: map[string]int64{}, caseIdentity: map[ScenarioID]LabObservation{}}
	m.injections = map[ScenarioID]int64{}
	m.maintenance = map[MaintenanceRef]*maintenanceWindow{}
	m.prepared = map[ScenarioID]*NativeReceipt{}
	m.committed = map[ScenarioID]bool{}
	m.dispatches = map[nativeDispatchKey]int64{}
	m.dispatchReceipts = map[nativeDispatchKey]bool{}
	m.requestTimeout = 10 * time.Second
	m.nativeBootReceipts = map[string]bool{}
	m.scales = map[string]campaignScale{}
	m.reconciled = map[campaignScaleKey]int64{}
	m.bursts = campaignBursts(mode, 0, duration)
	return m
}

// observeScale follows every accepted scale until an observation within its
// deadline shows that generation as reconciled. A later one proves nothing.
func (m *campaignMetrics) observeScale(e CampaignEvent) {
	if r := e.Sample; e.Type == "sample" && r != nil {
		at := e.ElapsedNS
		if r.MaintenanceCapturedNS > 0 {
			at = min(at, r.MaintenanceCapturedNS) // the response, not its record
		}
		if r.Lane == MutationLane && r.Status == "mutation_accepted" && r.Identity != "" {
			if _, open := m.scales[r.Identity]; open {
				m.scaleHidden = true
			}
			m.scales[r.Identity] = campaignScale{r.Generation, at}
			// A read that saw this generation first can be recorded first.
			if seen, ok := m.reconciled[campaignScaleKey{r.Identity, r.Generation}]; ok {
				m.scaleObserved(r.Identity, r.Generation, seen)
			}
		}
		if r.Lane == ReadLane && r.Status == "healthy" {
			m.scaleObserved(r.Identity, r.ObservedGeneration, at)
		}
	}
	if p := e.API; e.Type == "api" && p != nil && p.Action == "read" && p.HTTP == 200 && p.App != nil && p.App.State == "running" && p.App.ObservedImage == p.App.Image {
		m.scaleObserved(p.App.ID, p.App.Observed, e.ElapsedNS)
	}
}
func (m *campaignMetrics) scaleObserved(id string, generation, at int64) {
	key := campaignScaleKey{id, generation}
	if seen, ok := m.reconciled[key]; !ok || at < seen {
		m.reconciled[key] = at
	}
	if s, open := m.scales[id]; open && generation == s.generation && at-s.accepted <= int64(scaleDeadline) {
		delete(m.scales, id)
	}
}

// scalesObserved is for the offline reader. The controller enforces the same
// deadline while it runs.
func (m *campaignMetrics) scalesObserved() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.scales) != 0 || m.scaleHidden {
		return errors.New("campaign_scale_convergence_unproven")
	}
	return nil
}
func (m *campaignMetrics) interval(lane ControllerLane, at int64) time.Duration {
	switch lane {
	case ProbeLane, ResourceLane:
		return 5 * time.Second
	case MutationLane:
		return time.Minute
	case ReadLane:
		for _, b := range m.bursts {
			if time.Duration(at) >= b[0] && time.Duration(at) < b[1] {
				return 200 * time.Millisecond
			}
		}
		return time.Second
	}
	return 0
}
func (m *campaignMetrics) observe(e CampaignEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.Type == "manifest" && e.Manifest != nil {
		if e.Manifest.RequestTimeoutNS <= 0 || e.Manifest.RequestTimeoutNS > int64(10*time.Second) {
			m.invalid = true
		} else {
			m.requestTimeout = time.Duration(e.Manifest.RequestTimeoutNS)
		}
	}
	if e.Type == "started" {
		if m.started {
			m.invalid = true
		}
		m.started = true
		return
	}
	if !m.started {
		return
	}
	m.observeScale(e)
	switch e.Type {
	case "schedule_gap":
		switch e.Lane {
		case ProbeLane:
			m.gaps += 3
			if m.canaries {
				m.gaps += 2
			}
		case ReadLane, MutationLane, ResourceLane:
			m.gaps++
		}
	case "scenario_started":
		m.caseStart, m.caseOpen = e.ElapsedNS, true
		if e.Scenario == SSE {
			m.streamCase[0] = e.ElapsedNS
		}
	case "scenario_finished":
		m.caseOpen = false
		if e.Scenario == SSE {
			m.streamCase[1] = e.ElapsedNS
		}
		m.lastCaseEnd = e.ElapsedNS
	}
	m.observeReboot(e)
	if e.Native != nil {
		m.checkNativeBoot(e.Native, e.Scenario)
	}
	if e.Fault != nil && e.Fault.Native != nil {
		m.checkNativeBoot(e.Fault.Native, e.Scenario)
	}
	m.observeMaintenance(e)
	if e.Lab != nil {
		m.checkBootAt(e.Lab.Observation.Boot, e.Scenario, e.Lab.Observation.ObservedUTC)
	}
	if e.State != nil && e.State.Runtime != nil {
		m.checkBootAt(e.State.Runtime.Observation.Boot, e.Scenario, e.State.Runtime.Observation.ObservedUTC)
	}
	if e.Native != nil && e.Native.Observation != nil && !nativeScenario(e.Scenario) {
		m.checkBootAt(e.Native.Observation.Boot, e.Scenario, e.Native.Observation.ObservedUTC)
	}
	if e.Type == "fast_steady" {
		start, end := closingWindow(m.mode, m.lastCaseEnd)
		if !m.mode.eventDriven() || m.closing || end > m.duration || e.ScheduledNS != int64(end) || e.ElapsedNS > int64(start) {
			m.invalid = true
		} else {
			m.closing, m.duration = true, end
			m.bursts = campaignBursts(m.mode, start, end)
		}
		return
	}
	if e.Type == "fault_intent" {
		if _, exists := m.intents[e.Scenario]; exists {
			m.invalid = true
		}
		m.intents[e.Scenario] = e.ElapsedNS
		return
	}
	if e.Type == "state" && e.State != nil && e.State.Stage == "before" {
		// Earlier transcripts announce the fault before these snapshots, which
		// prove that nothing has been dispatched yet.
		if _, exists := m.intents[e.Scenario]; exists {
			m.intents[e.Scenario] = e.ElapsedNS
		}
		return
	}
	if e.Type == "live" && e.Live != nil && e.Live.Lab != nil && e.Scenario != "" {
		m.caseIdentity[e.Scenario] = e.Live.Lab.Observation
		m.checkBootAt(e.Live.Lab.Observation.Boot, e.Scenario, e.Live.Lab.Observation.ObservedUTC)
	}
	if e.Type == "native" && e.Native != nil && e.Native.Observation != nil && nativeScenario(e.Scenario) {
		o := *e.Native.Observation
		m.caseIdentity[e.Scenario] = o
		if o.ControlProcess != "" && o.Boot != "" {
			m.checkBootAt(o.Boot, e.Scenario, o.ObservedUTC)
			if e.Scenario != SocketLoss {
				m.planned[o.ControlProcess] = o.Boot
			}
		}
	}
	if e.Type == "scenario_finished" || e.Type == "recovery_verified" {
		for i := range m.faults {
			if m.faults[i].scenario == e.Scenario && m.faults[i].recovered == 0 {
				m.faults[i].recovered = e.ElapsedNS
			}
			if m.faults[i].scenario == e.Scenario && e.Type == "scenario_finished" {
				m.faults[i].closed = e.ElapsedNS
			}
		}
		if o, exists := m.caseIdentity[e.Scenario]; exists && o.ControlProcess != "" && o.Boot != "" {
			m.checkBootAt(o.Boot, e.Scenario, o.ObservedUTC)
			if e.Scenario != SocketLoss {
				m.planned[o.ControlProcess] = o.Boot
			}
		}
	}
	if e.Type == "fault" {
		if e.Fault == nil {
			m.invalid = true
			return
		}
		switch e.Fault.Phase {
		case Injection:
			if _, exists := m.injections[e.Scenario]; exists {
				m.invalid = true
			}
			m.injections[e.Scenario] = e.ElapsedNS
			if e.Scenario == SocketLoss {
				n := e.Fault.Native
				if n == nil {
					m.invalid = true
					return
				}
				at, ok := m.dispatches[dispatchKey(NativeDispatch{n.Operation, n.Lease, n.Nonce})]
				if !ok || n.Operation != NativeInject || at > e.ElapsedNS {
					m.invalid = true
					return
				}
				m.injections[e.Scenario] = at
			}
		case Impairment:
			if m.active != nil {
				m.invalid = true
				return
			}
			m.active = &campaignImpairment{scenario: e.Scenario, from: e.ElapsedNS}
			m.active.command = m.injections[e.Scenario]
			if from, exists := m.intents[e.Scenario]; exists {
				if from > e.ElapsedNS {
					m.invalid = true
				}
				m.active.from = from
			}
			if e.Scenario == SocketLoss {
				// Relay setup is a different, proof-backed task turnover. The
				// same-process outage starts at the actual injection, not setup.
				if m.active.command == 0 {
					m.invalid = true
				}
				m.active.from = m.active.command
			}
		case Restoration:
			if m.active == nil || m.active.scenario != e.Scenario || e.ElapsedNS < m.active.from {
				m.invalid = true
				return
			}
			m.active.to = e.ElapsedNS
			m.faults = append(m.faults, *m.active)
			m.active = nil
			delete(m.intents, e.Scenario)
			if e.Fault.Lab != nil {
				o := e.Fault.Lab.Observation
				if o.ControlProcess != "" && o.Boot != "" {
					m.checkBoot(o.Boot, e.Scenario)
					m.planned[o.ControlProcess] = o.Boot
				}
			}
		}
		return
	}
	if e.Type != "sample" || e.Sample == nil {
		return
	}
	r := e.Sample
	if r.Status == "schedule_gap" {
		m.invalid = true
		return
	}
	if r.MaintenanceCapturedNS < e.ScheduledNS || r.MaintenanceCapturedNS > e.ElapsedNS {
		m.invalid = true
	}
	if r.Lane == StreamLane {
		if r.Status == "invalid_response" {
			m.hardFailure = true
		}
		if r.Status == "stream_frames" && r.Count > 0 && uuidText.MatchString(r.Identity) {
			m.streamGap(m.streamIDs[r.Identity], min(e.ElapsedNS, int64(m.duration)))
			m.streamIDs[r.Identity] = e.ElapsedNS
		}
		if r.Status == "unavailable" || r.Status == "timeout" {
			m.streams = append(m.streams, campaignMetricSample{lane: StreamLane, at: e.ElapsedNS, elapsed: e.ElapsedNS, status: r.Status, maintenance: r.Maintenance, captured: r.MaintenanceCapturedNS})
		}
		return
	}
	if r.Status == "identity_mismatch" || r.Status == "failed" || r.Status == "invalid" || r.Status == "invalid_response" {
		m.hardFailure = true
	}
	if r.Lane != ReadLane && r.Lane != ProbeLane && r.Lane != MutationLane && r.Lane != ResourceLane {
		return
	}
	key := campaignMetricKey{r.Lane, r.Probe, e.ScheduledNS}
	interval := m.interval(r.Lane, e.ScheduledNS)
	if interval <= 0 || e.ScheduledNS < 0 || e.ScheduledNS >= int64(m.duration) || e.ScheduledNS%int64(interval) != 0 || e.ElapsedNS < e.ScheduledNS || r.LatencyNS < 0 || m.seen[key] || (r.Lane == MutationLane && e.ScheduledNS == 0) {
		m.invalid = true
		return
	}
	if r.Lane == ProbeLane {
		if r.Probe != LiveProbe && r.Probe != ReadyProbe && r.Probe != VersionProbe && !(m.canaries && (r.Probe == directCanary || r.Probe == ingressCanary)) {
			m.invalid = true
			return
		}
	} else if r.Probe != "" {
		m.invalid = true
		return
	}
	m.seen[key] = true
	m.samples = append(m.samples, campaignMetricSample{lane: r.Lane, probe: r.Probe, at: e.ScheduledNS, elapsed: e.ElapsedNS, latency: r.LatencyNS, status: r.Status, resource: r.Resources, maintenance: r.Maintenance, captured: r.MaintenanceCapturedNS})
	if r.Resources != nil && m.baseBoot == "" {
		m.baseBoot = r.Resources.Boot
		m.planned[r.Resources.Process] = m.baseBoot
	}
	if r.Resources != nil {
		observed := ""
		if r.ResourceReceipt != nil {
			observed = r.ResourceReceipt.Observation.ObservedUTC
		}
		m.checkBootAt(r.Resources.Boot, "", observed)
	}
}
func (m *campaignMetrics) expected() int64 {
	var n int64
	for at := time.Duration(0); at < m.duration; at += m.interval(ReadLane, int64(at)) {
		n++
	}
	for at := time.Duration(0); at < m.duration; at += 5 * time.Second {
		n += 4
		if m.canaries {
			n += 2
		}
	}
	for at := time.Minute; at < m.duration; at += time.Minute {
		n++
	}
	return n
}
func (m *campaignMetrics) excluded(s campaignMetricSample) bool {
	if m.maintenanceExcluded(s) {
		return true
	}
	for _, f := range m.faults {
		end := max(f.to, f.recovered, f.closed)
		if f.scenario == SocketLoss {
			end = max(f.to, f.recovered)
		}
		completed := s.elapsed
		if s.captured > 0 {
			completed = min(completed, s.captured) // not when the record was written
		}
		if completed < f.from || s.at > end {
			continue
		}
		switch f.scenario {
		case SocketLoss:
			if (s.lane == ProbeLane && s.probe == ReadyProbe) || s.lane == StreamLane {
				return true
			}
		case ObserverPath:
			if s.lane != ResourceLane && s.probe != directCanary && s.probe != ingressCanary {
				return true
			}
		case EngineRestart, Crash, Shutdown, Restore, Rotation, Reboot:
			return true
		case DiskPressure:
			if s.lane == MutationLane || (s.lane == ProbeLane && s.probe == ReadyProbe) {
				return true
			}
		case IngressLoss:
			if s.lane == ProbeLane && s.probe == ingressCanary {
				return true
			}
		}
	}
	return false
}

// streamSilence is the longest time in which a consumer may report no frame.
// The fixture logs all the time and each consumer reports about every six seconds.
// The limit is above the consumer's own idle timeout of 30 seconds.
const streamSilence = 45 * time.Second

func (m *campaignMetrics) streamGap(from, to int64) {
	if to-from > int64(streamSilence) {
		m.streamGaps = append(m.streamGaps, [2]int64{from, to})
	}
}

// streamSilent is the part of a gap that no planned interruption explains.
func (m *campaignMetrics) streamSilent(gap [2]int64) int64 {
	planned := [][2]int64{m.streamCase}
	for _, f := range m.faults {
		if m.excluded(campaignMetricSample{lane: StreamLane, at: f.from, elapsed: f.from}) {
			end := max(f.to, f.recovered)
			if f.scenario != SocketLoss { // as in excluded
				end = max(end, f.closed)
			}
			planned = append(planned, [2]int64{f.from, end})
		}
	}
	for _, w := range m.maintenance {
		if w.closed && w.command && w.observed && w.ref.Phase != intentFreeze {
			planned = append(planned, [2]int64{w.from, w.to})
		}
	}
	sort.Slice(planned, func(i, j int) bool { return planned[i][0] < planned[j][0] })
	silent, at := int64(0), gap[0]
	for _, p := range planned {
		if p[1] <= at || p[0] >= gap[1] {
			continue
		}
		silent += max(0, p[0]-at)
		at = max(at, p[1])
	}
	return silent + max(0, gap[1]-at)
}

func metricP95(a []int64) int64 {
	if len(a) == 0 {
		return -1
	}
	b := append([]int64(nil), a...)
	sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
	return b[(len(b)*95+99)/100-1]
}

func (m *campaignMetrics) evaluate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.invalid || m.hardFailure || !m.started || m.active != nil || len(m.intents) != 0 {
		return errors.New("campaign_metric_evidence_invalid")
	}
	for _, w := range m.maintenance {
		if !w.closed || !w.command || (w.ref.Phase != intentFreeze && !w.observed) {
			return errors.New("campaign_maintenance_evidence_invalid")
		}
	}
	if m.reboot != nil && !m.reboot.promoted {
		return errors.New("campaign_reboot_evidence_invalid")
	}
	for key := range m.dispatches {
		if !m.dispatchReceipts[key] {
			return errors.New("campaign_dispatch_evidence_invalid")
		}
	}
	for _, s := range m.samples {
		if m.mutationFrozen(s) && (s.status == "mutation_accepted" || s.status == "healthy") {
			return errors.New("campaign_frozen_mutation_backfilled")
		}
		if s.maintenance != nil && !m.maintenanceExcluded(s) {
			return errors.New("campaign_maintenance_evidence_invalid")
		}
		if s.status == "maintenance_paused" && !m.maintenanceExcluded(s) {
			return errors.New("campaign_maintenance_evidence_invalid")
		}
	}
	for _, s := range m.streams {
		if s.maintenance != nil && !m.maintenanceExcluded(s) {
			return errors.New("campaign_maintenance_evidence_invalid")
		}
	}
	if int64(len(m.samples))*1000 < m.expected()*995 {
		return errors.New("campaign_observation_coverage_failed")
	}
	for _, f := range m.faults {
		budget := recoveryBudget(f.scenario)
		from := f.to
		if f.scenario == Reboot {
			from = f.command
		}
		if f.recovered < from || f.recovered-from > int64(budget) {
			return errors.New("campaign_recovery_budget_failed")
		}
	}
	if len(m.streamIDs) != 2 {
		return errors.New("campaign_sustained_stream_evidence_missing")
	}
	gaps := append([][2]int64{}, m.streamGaps...)
	for _, last := range m.streamIDs {
		if int64(m.duration)-last > int64(streamSilence) {
			gaps = append(gaps, [2]int64{last, int64(m.duration)})
		}
	}
	for _, g := range gaps {
		if m.streamSilent(g) > int64(streamSilence) {
			return errors.New("campaign_sustained_stream_silent")
		}
	}
	for _, s := range m.streams {
		if !m.excluded(s) {
			return errors.New("campaign_unplanned_stream_failure")
		}
	}
	type endpoint struct {
		lane  ControllerLane
		probe ProbeID
	}
	counts := map[endpoint][2]int64{}
	previous := map[endpoint]int64{}
	var reads, mutations []int64
	ordered := append([]campaignMetricSample(nil), m.samples...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].at < ordered[j].at })
	for _, s := range ordered {
		key := endpoint{s.lane, s.probe}
		last, exists := previous[key]
		if !exists {
			last = 0
		}
		gap := s.elapsed - last - int64(m.interval(s.lane, s.at))
		if gap > int64(30*time.Second) && m.unexplainedGap(s, last+int64(m.interval(s.lane, s.at)), s.elapsed) > int64(30*time.Second) {
			return errors.New("campaign_observation_gap_failed")
		}
		previous[key] = s.elapsed
		if s.lane == ResourceLane {
			continue
		}
		if m.excluded(s) {
			continue
		}
		n := counts[key]
		n[0]++
		good := s.status == "healthy" || (s.lane == MutationLane && s.status == "mutation_accepted")
		if good {
			n[1]++
			if s.lane == ReadLane {
				reads = append(reads, s.latency)
			}
			if s.lane == MutationLane {
				mutations = append(mutations, s.latency)
			}
		}
		counts[key] = n
	}
	for key, n := range counts {
		if n[0] == 0 || n[1]*1000 < n[0]*999 {
			return errors.New("campaign_normal_availability_failed")
		}
		if int64(m.duration)-previous[key]-int64(m.interval(key.lane, int64(m.duration)-1)) > int64(30*time.Second) {
			return errors.New("campaign_terminal_gap_failed")
		}
	}
	if at, exists := previous[endpoint{lane: ResourceLane}]; !exists || int64(m.duration)-at-int64(5*time.Second) > int64(30*time.Second) {
		return errors.New("campaign_terminal_resource_gap_failed")
	}
	endpoints := 5
	if m.canaries {
		endpoints = 7
	}
	if len(counts) != endpoints || metricP95(reads) < 0 || metricP95(reads) > int64(250*time.Millisecond) || metricP95(mutations) < 0 || metricP95(mutations) > int64(750*time.Millisecond) {
		return errors.New("campaign_latency_or_endpoint_failed")
	}
	return m.resourceStability(ordered)
}

func (m *campaignMetrics) resourceStability(samples []campaignMetricSample) error {
	window := m.mode.steadyWindow()
	var earlyRSS, lateRSS, earlyFD, lateFD []int64
	processes := map[string][]*CampaignResources{}
	lastCPU := map[string]uint64{}
	for _, s := range samples {
		if s.lane != ResourceLane {
			continue
		}
		r := s.resource
		if r == nil {
			if s.status != "unavailable" && s.status != "timeout" && s.status != "cancelled" {
				return errors.New("campaign_resource_hard_failure")
			}
			if m.excluded(s) {
				continue
			}
			return errors.New("campaign_resource_observation_missing")
		}
		if !r.valid() || r.OOMKilled || r.Restarts != 0 {
			return errors.New("campaign_resource_hard_failure")
		}
		// A fault permits absence, not an extra unaccounted process. Every
		// observed replacement must have its independently checked case receipt.
		if m.planned[r.Process] != r.Boot {
			return errors.New("campaign_unplanned_process_or_boot")
		}
		if prior, exists := lastCPU[r.Process]; exists && r.CPUTimeNS < prior {
			return errors.New("campaign_process_counter_regressed")
		}
		lastCPU[r.Process] = r.CPUTimeNS
		processes[r.Process] = append(processes[r.Process], r)
		if time.Duration(s.at) < window {
			earlyRSS = append(earlyRSS, int64(r.RSSBytes))
			earlyFD = append(earlyFD, int64(r.FDs))
		}
		if time.Duration(s.at) >= m.duration-window {
			lateRSS = append(lateRSS, int64(r.RSSBytes))
			lateFD = append(lateFD, int64(r.FDs))
		}
	}
	minimum := int(window/(5*time.Second)) * 995 / 1000
	if len(earlyRSS) < minimum || len(lateRSS) < minimum {
		return errors.New("campaign_steady_window_missing")
	}
	check := func(early, late []int64, floor int64) bool {
		a, b := metricP95(early), metricP95(late)
		return a >= 0 && b >= 0 && b-a <= max(a/5, floor)
	}
	if !check(earlyRSS, lateRSS, 32<<20) || !check(earlyFD, lateFD, 8) {
		return errors.New("campaign_resource_growth_failed")
	}
	// Check every long uninterrupted process, not just the final post-restart PID.
	for _, interval := range processes {
		if len(interval) < 360 {
			continue
		}
		n := min(120, len(interval)/4)
		var firstRSS, lastRSS, firstFD, lastFD []int64
		for i := 0; i < n; i++ {
			firstRSS = append(firstRSS, int64(interval[i].RSSBytes))
			firstFD = append(firstFD, int64(interval[i].FDs))
			lastRSS = append(lastRSS, int64(interval[len(interval)-n+i].RSSBytes))
			lastFD = append(lastFD, int64(interval[len(interval)-n+i].FDs))
		}
		if !check(firstRSS, lastRSS, 32<<20) || !check(firstFD, lastFD, 8) {
			return errors.New("campaign_process_interval_growth_failed")
		}
	}
	return nil
}
