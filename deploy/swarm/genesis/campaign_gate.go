package genesis

import (
	"bufio"
	"bytes"
	"io"
	"sort"
	"time"
)

type EndpointProgress struct {
	Lane         ControllerLane `json:"lane"`
	Probe        ProbeID        `json:"probe,omitempty"`
	Observations int64          `json:"observations"`
	Successes    int64          `json:"successes"`
}

type CampaignProgress struct {
	ElapsedNS     int64              `json:"elapsed_ns"`
	Expected      int64              `json:"expected_observations_upper_bound"`
	Observed      int                `json:"observed"`
	Endpoints     []EndpointProgress `json:"endpoints"`
	ReadP95NS     int64              `json:"read_p95_ns"`
	MutationP95NS int64              `json:"mutation_p95_ns"`
	Failure       string             `json:"failure,omitempty"`
	Irrecoverable string             `json:"irrecoverable_rule,omitempty"`
}

type CampaignGateResult struct {
	Status   string                 `json:"status"`
	Rubric   string                 `json:"rubric"`
	Progress CampaignProgress       `json:"progress"`
	Evidence CampaignEvidenceResult `json:"evidence"`
}

// Only complete newline-terminated records belong to a snapshot of a growing
// file. The complete reader still requires a final newline for acceptance.
func campaignPrefixLine(data []byte, eof bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if eof {
		return 0, nil, bufio.ErrFinalToken
	}
	return 0, nil, nil
}

func CheckCampaignGate(input io.ReadSeeker, g LabGuard, mode ControllerMode, bundle, trust string) (r CampaignGateResult) {
	r.Status, r.Rubric = "invalid", "incomplete"
	if input == nil || !g.validate() || g.Faults == nil || !mode.Integrated() || !placementAllowed(mode, g) || (bundle == "") != (trust == "") {
		return r
	}
	// Independently replay the metric producer's view. The complete reader may
	// reject a semantic event before EOF (e.g. failed/rubric_failed). It must
	// never hide the metrics diagnosis or treat this replay as verification.
	m := newCampaignMetrics(mode, g.controllerOnTarget())
	m.canaries = true
	scan := bufio.NewScanner(io.LimitReader(input, MaxCampaignEvidence+1))
	scan.Buffer(make([]byte, 4096), 65536)
	scan.Split(campaignPrefixLine)
	var elapsed int64
	var seq uint64
	var collection bool
	var previous string
	for scan.Scan() {
		line := scan.Bytes()
		var e CampaignEvent
		if decodeLab(line, &e) != nil || !validCampaignEvent(e, g.RunID) || e.Schema != CampaignVersion || e.RunID != g.RunID || e.Sequence != seq+1 || e.Previous != previous || e.ElapsedNS < elapsed || e.ElapsedNS > int64(27*time.Hour) || seq >= 500000 {
			break
		}
		seq, elapsed, previous = e.Sequence, e.ElapsedNS, hashLab(line)
		m.observe(e)
		collection = collection || e.Witness != nil && e.Witness.Operation == WitnessCollectionEnd || e.Type == "cleanup_started" && elapsed >= int64(m.duration)
	}
	r.Progress = m.progress(elapsed)
	if collection {
		r.Rubric = "pass"
		if err := m.evaluate(); err != nil {
			r.Rubric = err.Error()
		}
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return r
	}
	r.Evidence = verifyCampaignEvidenceWithPrefix(input, g, mode, bundle, trust, true)
	if r.Progress.Irrecoverable == "" && r.Evidence.PrefixCleanupSequence != 0 {
		r.Progress.Irrecoverable = "scenario_cleanup_facts_incomplete"
	}
	if len(r.Evidence.CleanupMissing) > 0 && r.Evidence.Rule == "" {
		r.Evidence.Rule = "cleanup_facts_incomplete"
	}
	switch {
	case r.Evidence.End == "invalid_evidence" || r.Evidence.Rule == "cleanup_facts_incomplete" || r.Progress.Irrecoverable != "" || r.Rubric != "pass" && r.Rubric != "incomplete":
		r.Status = "failed"
	case r.Evidence.End == "incomplete_evidence":
		r.Status = "incomplete"
	default:
		r.Status = "pass"
	}
	return r
}

func (m *campaignMetrics) progress(elapsed int64) CampaignProgress {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := CampaignProgress{ElapsedNS: elapsed, Expected: m.expected(), Observed: len(m.samples), ReadP95NS: -1, MutationP95NS: -1}
	// Before the final reservation is announced the late burst may be
	// anywhere. Add its full additional capacity to the optimistic ceiling.
	readMax := (m.duration + time.Second - 1) / time.Second
	for _, b := range m.bursts {
		readMax += (b[1] - b[0]) / time.Second * 4
	}
	if m.mode.eventDriven() && !m.closing {
		p.Expected += int64(closingCeiling(m.mode)/time.Second) * 4
		readMax += closingCeiling(m.mode) / time.Second * 4
	}
	if m.invalid || m.hardFailure {
		p.Irrecoverable = "campaign_metric_evidence_invalid"
	}
	if p.Irrecoverable == "" && int64(m.gaps)*1000 > p.Expected*5 {
		p.Irrecoverable = "campaign_observation_coverage_failed"
	}
	for _, f := range m.faults {
		if recoveryExpired(f, elapsed) && p.Irrecoverable == "" {
			p.Irrecoverable = "campaign_recovery_budget_failed"
		}
	}
	if p.Irrecoverable == "" && m.active != nil && m.active.scenario == Reboot && recoveryExpired(*m.active, elapsed) {
		p.Irrecoverable = "campaign_recovery_budget_failed"
	}
	for _, r := range m.samples {
		if r.resource != nil && (r.resource.OOMKilled || r.resource.Restarts != 0) && p.Irrecoverable == "" {
			p.Irrecoverable = "campaign_resource_hard_failure"
		}
	}
	// An open case can still establish a maintenance/fault exclusion. Only
	// use observations strictly before its start for irreversible counts.
	cutoff := elapsed
	if m.caseOpen {
		cutoff = m.caseStart
	}
	for _, s := range m.streams {
		if p.Irrecoverable == "" && s.elapsed < cutoff && s.captured < cutoff && !m.excluded(s) {
			p.Irrecoverable = "campaign_unplanned_stream_failure"
		}
	}
	stats := map[campaignMetricKey]*EndpointProgress{}
	for _, lane := range []ControllerLane{ReadLane, MutationLane} {
		stats[campaignMetricKey{lane: lane}] = &EndpointProgress{Lane: lane}
	}
	probes := []ProbeID{LiveProbe, ReadyProbe, VersionProbe}
	if m.canaries {
		probes = append(probes, directCanary, ingressCanary)
	}
	for _, probe := range probes {
		stats[campaignMetricKey{lane: ProbeLane, probe: probe}] = &EndpointProgress{Lane: ProbeLane, Probe: probe}
	}
	failures := map[campaignMetricKey]int64{}
	var reads, mutations []int64
	var slowRead, slowMutation int64
	for _, s := range m.samples {
		if m.excluded(s) {
			continue
		}
		if s.lane == ResourceLane {
			if p.Irrecoverable == "" && s.resource == nil && s.elapsed < cutoff && s.captured < cutoff {
				p.Irrecoverable = "campaign_resource_observation_missing"
			}
			continue
		}
		key := campaignMetricKey{lane: s.lane, probe: s.probe}
		count := stats[key]
		count.Observations++
		if s.status != "healthy" && !(s.lane == MutationLane && s.status == "mutation_accepted") {
			if s.elapsed < cutoff && s.captured < cutoff {
				failures[key]++
			}
			continue
		}
		count.Successes++
		switch s.lane {
		case ReadLane:
			reads = append(reads, s.latency)
			if s.elapsed < cutoff && s.captured < cutoff && s.latency > int64(250*time.Millisecond) {
				slowRead++
			}
		case MutationLane:
			mutations = append(mutations, s.latency)
			if s.elapsed < cutoff && s.captured < cutoff && s.latency > int64(750*time.Millisecond) {
				slowMutation++
			}
		}
	}
	p.ReadP95NS, p.MutationP95NS = metricP95(reads), metricP95(mutations)
	p.Endpoints = make([]EndpointProgress, 0, len(stats))
	for key, count := range stats {
		p.Endpoints = append(p.Endpoints, *count)
		maxSlots := int64(readMax)
		if key.lane == ProbeLane {
			maxSlots = int64((m.duration + 5*time.Second - 1) / (5 * time.Second))
		}
		if key.lane == MutationLane {
			maxSlots = int64((m.duration - 1) / time.Minute)
		}
		if p.Irrecoverable == "" && failures[key]*1000 > maxSlots {
			p.Irrecoverable = "campaign_normal_availability_failed"
		}
	}
	sort.Slice(p.Endpoints, func(i, j int) bool {
		a, b := p.Endpoints[i], p.Endpoints[j]
		if a.Lane != b.Lane {
			return a.Lane < b.Lane
		}
		return a.Probe < b.Probe
	})
	// Nearest-rank P95 permits floor(N/20) above-threshold successes.
	if p.Irrecoverable == "" && (slowRead > int64(readMax)/20 || slowMutation > int64((m.duration-1)/time.Minute)/20) {
		p.Irrecoverable = "campaign_latency_or_endpoint_failed"
	}
	return p
}

func recoveryExpired(f campaignImpairment, elapsed int64) bool {
	from := f.to
	if f.scenario == Reboot {
		from = f.command
	}
	if from == 0 {
		return false
	}
	if f.recovered != 0 {
		return f.recovered < from || f.recovered-from > int64(recoveryBudget(f.scenario))
	}
	return elapsed-from > int64(recoveryBudget(f.scenario))
}

func recoveryBudget(s ScenarioID) time.Duration {
	switch s {
	case SocketLoss, ObserverPath, Crash, Shutdown:
		return 120 * time.Second
	case EngineRestart, IngressLoss, DiskPressure:
		return 180 * time.Second
	default:
		return 300 * time.Second
	}
}
