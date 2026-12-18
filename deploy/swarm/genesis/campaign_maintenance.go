package genesis

import (
	"context"
	"errors"
	"io"
	"net"
	"sort"
	"time"
)

// These are controller observations, not an operator-supplied exemption. The
// reducer accepts a completed window only with its signed native command,
// replacement observation and final case proof. Canary failures are never
// attributed to a control-plane task replacement.
type maintenancePhase string

const (
	intentFreeze  maintenancePhase = "intent_freeze"
	relaySetup    maintenancePhase = "relay_setup"
	directRestore maintenancePhase = "direct_restore"
)

type MaintenanceRef struct {
	Scenario ScenarioID       `json:"scenario"`
	Lease    string           `json:"lease"`
	Phase    maintenancePhase `json:"phase"`
}

func (r MaintenanceRef) valid() bool {
	return nativeScenario(r.Scenario) && digest.MatchString(r.Lease) &&
		(r.Phase == intentFreeze || (r.Scenario == SocketLoss && (r.Phase == relaySetup || r.Phase == directRestore)))
}

type CampaignMaintenance struct {
	Ref        MaintenanceRef `json:"ref"`
	Stage      string         `json:"stage"`
	CapturedNS int64          `json:"captured_ns"`
}

type NativeDispatch struct {
	Operation NativeOperation `json:"operation"`
	Lease     string          `json:"lease"`
	Nonce     string          `json:"nonce"`
}

func (p NativeDispatch) valid() bool {
	return (p.Operation == NativeConfigure || p.Operation == NativeReverse || p.Operation == NativeInject) && digest.MatchString(p.Lease) && labSession.MatchString(p.Nonce)
}

type nativeDispatchKey struct {
	op           NativeOperation
	lease, nonce string
}

func dispatchKey(p NativeDispatch) nativeDispatchKey {
	return nativeDispatchKey{p.Operation, p.Lease, p.Nonce}
}

type maintenanceWindow struct {
	ref                       MaintenanceRef
	from, to                  int64
	closed, command, observed bool
	before                    LabObservation
	commandReceipt            *NativeReceipt
	control                   *LabObservation
}
type intentInterval struct{ from, to time.Time }

func (c *campaignNativeCase) beginMaintenance(ctx context.Context, phase maintenancePhase) (func(...func()) error, error) {
	r := MaintenanceRef{c.id, c.lease, phase}
	b := c.b
	b.maintenanceMu.Lock()
	if !r.valid() || (phase == intentFreeze && b.intentMaintenance != nil) {
		b.maintenanceMu.Unlock()
		return nil, liveInvalid("collector")
	}
	if err := readSlotError(ctx); err != nil {
		b.maintenanceMu.Unlock()
		return nil, err
	}
	now := time.Now()
	at := int64(0)
	if !b.campaignStart.IsZero() {
		at = int64(now.Sub(b.campaignStart))
	}
	if phase == intentFreeze {
		b.intentMaintenance = &r
		b.intentIntervals = append(b.intentIntervals, intentInterval{from: now})
	}
	b.maintenanceMu.Unlock()
	if c.emit(CampaignEvent{Type: "maintenance", Scenario: c.id, Maintenance: &CampaignMaintenance{r, "begin", at}}) != nil {
		c.clearMaintenance(phase)
		return nil, liveInvalid("collector")
	}
	if err := readSlotError(ctx); err != nil {
		c.clearMaintenance(phase)
		return nil, err
	}
	return func(beforeWrite ...func()) error {
		at := c.clearMaintenance(phase)
		for _, f := range beforeWrite {
			f()
		}
		err := c.emit(CampaignEvent{Type: "maintenance", Scenario: c.id, Maintenance: &CampaignMaintenance{r, "end", at}})
		return err
	}, nil
}

func (c *campaignNativeCase) clearMaintenance(phase maintenancePhase) int64 {
	b := c.b
	b.maintenanceMu.Lock()
	defer b.maintenanceMu.Unlock()
	now := time.Now()
	if phase == intentFreeze && b.intentMaintenance != nil && *b.intentMaintenance == (MaintenanceRef{c.id, c.lease, phase}) {
		b.intentMaintenance = nil
		if phase == intentFreeze && len(b.intentIntervals) > 0 {
			b.intentIntervals[len(b.intentIntervals)-1].to = now
		}
	}
	if b.campaignStart.IsZero() {
		return 0
	}
	return int64(now.Sub(b.campaignStart))
}

func (b *campaignRuntime) lockIntent(ctx context.Context) error {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if err := readSlotError(ctx); err != nil {
			return err
		}
		if b.intentGate.TryLock() {
			if err := readSlotError(ctx); err != nil {
				b.intentGate.Unlock()
				return err
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (b *campaignRuntime) currentMaintenance(intent bool) *MaintenanceRef {
	r, _ := b.maintenanceSample(intent)
	return r
}
func (b *campaignRuntime) maintenanceSample(intent bool) (*MaintenanceRef, int64) {
	b.maintenanceMu.Lock()
	defer b.maintenanceMu.Unlock()
	var at int64
	if !b.campaignStart.IsZero() {
		at = int64(time.Since(b.campaignStart))
	}
	if intent && b.intentMaintenance != nil {
		copy := *b.intentMaintenance
		return &copy, at
	}
	return nil, at
}
func (b *campaignRuntime) startCampaign(start time.Time) { b.campaignStart = start }
func (b *campaignRuntime) annotateTurnoverRow(r ControllerRow) ControllerRow {
	// Capture is required for every observation, independently of whether
	// the reader may attribute its availability to a proved turnover.
	r.Maintenance, r.MaintenanceCapturedNS = b.maintenanceSample(false)
	return r
}

type observationCaptureKey struct{}

// One state per synchronous sampling job; never shared by separate workers.
// Capture at the transport completion, BEFORE any evidence observer can block.
type observationCapture struct {
	decorate func(ControllerRow) ControllerRow
	lane     ControllerLane
	probe    ProbeID
	row      ControllerRow
	seen     bool
}

func withObservationCapture(ctx context.Context, lane ControllerLane, decorate func(ControllerRow) ControllerRow) context.Context {
	return context.WithValue(ctx, observationCaptureKey{}, &observationCapture{decorate: decorate, lane: lane})
}
func captureObservation(ctx context.Context) {
	if c, ok := ctx.Value(observationCaptureKey{}).(*observationCapture); ok {
		c.row = c.decorate(ControllerRow{Lane: c.lane, Probe: c.probe})
		c.seen = true
	}
}
func startProbeCapture(ctx context.Context, probe ProbeID) {
	if c, ok := ctx.Value(observationCaptureKey{}).(*observationCapture); ok {
		c.probe = probe
		c.seen = false
	}
}
func capturedObservation(ctx context.Context, row ControllerRow) ControllerRow {
	if c, ok := ctx.Value(observationCaptureKey{}).(*observationCapture); ok {
		if !c.seen {
			captureObservation(ctx)
		}
		row.Maintenance, row.MaintenanceCapturedNS = c.row.Maintenance, c.row.MaintenanceCapturedNS
	}
	return row
}

type mutationSlotKey struct{}

func (b *campaignRuntime) slotWasFrozen(ctx context.Context) bool {
	slot, ok := ctx.Value(mutationSlotKey{}).(time.Time)
	if !ok {
		return false
	}
	b.maintenanceMu.Lock()
	defer b.maintenanceMu.Unlock()
	for _, span := range b.intentIntervals {
		if !span.to.IsZero() && !slot.Before(span.from) && !slot.After(span.to) {
			return true
		}
	}
	return false
}

// A frozen mutation slot is observed on its original schedule, not queued
// behind the fault and later backfilled as a successful mutation. There is no
// network call or generation change in this path. The signed case lease and
// explicit begin/end window are verified again by the independent reader.
func (b *campaignRuntime) acquireIntent(ctx context.Context) (*ControllerRow, bool) {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if readSlotError(ctx) != nil {
			return &ControllerRow{Lane: MutationLane, Status: "cancelled"}, false
		}
		if b.slotWasFrozen(ctx) {
			return &ControllerRow{Lane: MutationLane, Status: "schedule_gap"}, false
		}
		if b.intentGate.TryRLock() {
			if readSlotError(ctx) != nil {
				b.intentGate.RUnlock()
				return &ControllerRow{Lane: MutationLane, Status: "cancelled"}, false
			}
			if b.slotWasFrozen(ctx) {
				b.intentGate.RUnlock()
				return &ControllerRow{Lane: MutationLane, Status: "schedule_gap"}, false
			}
			return nil, true
		}
		if ref, at := b.maintenanceSample(true); ref != nil {
			if readSlotError(ctx) != nil {
				return &ControllerRow{Lane: MutationLane, Status: "cancelled"}, false
			}
			if slot, ok := ctx.Value(mutationSlotKey{}).(time.Time); ok {
				b.maintenanceMu.Lock()
				before := len(b.intentIntervals) == 0 || slot.Before(b.intentIntervals[len(b.intentIntervals)-1].from)
				b.maintenanceMu.Unlock()
				if before {
					return &ControllerRow{Lane: MutationLane, Status: "schedule_gap"}, false
				}
			}
			return &ControllerRow{Lane: MutationLane, Status: "maintenance_paused", Maintenance: ref, MaintenanceCapturedNS: at}, false
		}
		select {
		case <-ctx.Done():
			return &ControllerRow{Lane: MutationLane, Status: "cancelled"}, false
		case <-tick.C:
		}
	}
}

func sameControl(a, b LabObservation) bool {
	return a.ControlProcess == b.ControlProcess && a.ControlTask == b.ControlTask && a.ControlContainer == b.ControlContainer && a.Boot == b.Boot
}

func replacementControl(a, b LabObservation) bool {
	return digest.MatchString(a.ControlProcess) && digest.MatchString(a.ControlTask) && digest.MatchString(a.ControlContainer) &&
		digest.MatchString(b.ControlProcess) && digest.MatchString(b.ControlTask) && digest.MatchString(b.ControlContainer) &&
		a.ControlProcess != b.ControlProcess && a.ControlTask != b.ControlTask && a.ControlContainer != b.ControlContainer && a.Boot == b.Boot &&
		a.Configuration == b.Configuration && a.Engine == b.Engine && a.Source == b.Source && a.ControlImage == b.ControlImage && a.CandidateManifest == b.CandidateManifest
}

func (m *campaignMetrics) observeMaintenance(e CampaignEvent) {
	if e.Type == "native_dispatch" {
		p := e.Dispatch
		if p == nil || !p.valid() || e.Scenario != SocketLoss {
			m.invalid = true
			return
		}
		key := dispatchKey(*p)
		if _, exists := m.dispatches[key]; exists {
			m.invalid = true
			return
		}
		m.dispatches[key] = e.ElapsedNS
		if len(m.dispatches) > 3 {
			m.invalid = true
		}
	}
	if e.Type == "maintenance" {
		p := e.Maintenance
		if p == nil || !p.Ref.valid() || p.Ref.Scenario != e.Scenario || p.CapturedNS < 0 || p.CapturedNS > e.ElapsedNS {
			m.invalid = true
			return
		}
		w := m.maintenance[p.Ref]
		if p.Stage == "begin" {
			prepared := m.prepared[e.Scenario]
			if w != nil || prepared == nil || prepared.Lease != p.Ref.Lease || m.committed[e.Scenario] {
				m.invalid = true
				return
			}
			before := m.caseIdentity[e.Scenario]
			for _, open := range m.maintenance {
				if !open.closed && open.ref.Phase != intentFreeze && p.Ref.Phase != intentFreeze {
					m.invalid = true
					return
				}
			}
			if p.Ref.Phase == relaySetup && m.injections[SocketLoss] != 0 {
				m.invalid = true
				return
			}
			if p.Ref.Phase == directRestore {
				recovered := false
				for _, f := range m.faults {
					if f.scenario == SocketLoss && f.recovered > 0 {
						recovered = true
					}
				}
				if !recovered {
					m.invalid = true
					return
				}
			}
			if p.Ref.Phase != intentFreeze && before.ControlProcess == "" {
				m.invalid = true
				return
			}
			m.maintenance[p.Ref] = &maintenanceWindow{ref: p.Ref, from: p.CapturedNS, before: before}
		} else if p.Stage == "end" {
			if w == nil || w.closed || p.CapturedNS < w.from || !w.command || (p.Ref.Phase != intentFreeze && (!w.observed || w.to-w.from > int64(120*time.Second))) || (p.Ref.Phase == intentFreeze && !m.committed[e.Scenario]) {
				m.invalid = true
				return
			}
			if p.Ref.Phase == intentFreeze {
				w.to = p.CapturedNS
			}
			w.closed = true
		} else {
			m.invalid = true
		}
	}
	if n := e.Native; e.Type == "native" && n != nil {
		if e.Scenario == SocketLoss && (n.Operation == NativeConfigure || n.Operation == NativeReverse || n.Operation == NativeInject) {
			key := dispatchKey(NativeDispatch{n.Operation, n.Lease, n.Nonce})
			if at, exists := m.dispatches[key]; !exists || at > e.NativeCapturedNS || e.NativeCapturedNS > e.ElapsedNS || m.dispatchReceipts[key] {
				m.invalid = true
			} else {
				m.dispatchReceipts[key] = true
				m.dispatches[key] = e.NativeCapturedNS
			}
		}
		if n.Operation == NativePrepare {
			if m.prepared[e.Scenario] != nil {
				m.invalid = true
			}
			copy := *n
			m.prepared[e.Scenario] = &copy
		}
		if n.Operation == NativeCommit && n.Stage == "committed" && n.Restored {
			m.committed[e.Scenario] = true
		}
		if e.Scenario == SocketLoss && n.Operation == NativeInject {
			w := m.maintenance[MaintenanceRef{SocketLoss, n.Lease, relaySetup}]
			if w == nil || !w.closed || !w.observed {
				m.invalid = true
			}
		}
		if e.Scenario == SocketLoss && n.Operation == NativeCommit {
			w := m.maintenance[MaintenanceRef{SocketLoss, n.Lease, directRestore}]
			if w == nil || !w.closed || w.control == nil || n.Observation == nil || !sameControl(*w.control, *n.Observation) || n.Observation.Mount != w.control.Mount || n.CurrentSpec != n.OriginalSpec {
				m.invalid = true
			}
		}
		for _, w := range m.maintenance {
			if w.closed || w.ref.Scenario != e.Scenario || w.ref.Lease != n.Lease {
				continue
			}
			if w.ref.Phase == intentFreeze {
				if n.Operation == NativeCommit && n.Restored && n.Stage == "committed" {
					w.command = true
				}
				continue
			}
			command := NativeConfigure
			if w.ref.Phase == directRestore {
				command = NativeReverse
			}
			if n.Operation == command {
				if w.command {
					m.invalid = true
					continue
				}
				w.command = true
				at, ok := m.dispatches[dispatchKey(NativeDispatch{n.Operation, n.Lease, n.Nonce})]
				if !ok || at < w.from || at > e.ElapsedNS {
					m.invalid = true
					continue
				}
				w.from = at
				copy := *n
				w.commandReceipt = &copy
			}
			if n.Operation == NativeObserve && w.command && n.Observation != nil {
				c := w.commandReceipt
				valid := c != nil && n.OriginalSpec == c.OriginalSpec && n.CurrentSpec == c.CurrentSpec && replacementControl(w.before, *n.Observation)
				if w.ref.Phase == relaySetup {
					valid = valid && !n.Injected && n.Stage == "configured" && n.CurrentSpec != n.OriginalSpec && digest.MatchString(n.Observation.Mount) && n.Observation.Mount != hashLab([]byte("/var/run/docker.sock"))
				} else {
					valid = valid && n.Restored && n.Stage == "restored" && n.CurrentSpec == n.OriginalSpec && n.Observation.Mount == hashLab([]byte("/var/run/docker.sock"))
				}
				if !valid {
					m.invalid = true
				} else if !w.observed {
					if e.NativeCapturedNS < w.from || e.NativeCapturedNS > e.ElapsedNS {
						m.invalid = true
						continue
					}
					w.observed = true
					w.to = e.NativeCapturedNS
					copy := *n.Observation
					w.control = &copy
					m.planned[copy.ControlProcess] = copy.Boot
				} else if !sameControl(*w.control, *n.Observation) {
					m.invalid = true
				}
			}
		}
	}
}

func (m *campaignMetrics) mutationFrozen(s campaignMetricSample) bool {
	if s.lane != MutationLane {
		return false
	}
	for _, w := range m.maintenance {
		if w.ref.Phase == intentFreeze && w.closed && s.at >= w.from && s.at <= w.to {
			return true
		}
	}
	return false
}

func resourceTemporarilyUnavailable(r LabReceipt, err error) bool {
	if err == nil {
		return false
	}
	if r.Observation.Resources != nil {
		return false
	}
	if r.Schema != "" {
		return r.Reason == "not_converged" || r.Reason == "transport" || r.Reason == "deadline"
	}
	// Only this fixed client classification denotes a failed HTTP exchange;
	// response/schema/HMAC/signature/sequence/guard failures remain hard.
	return err.Error() == "lab_transport"
}

func (m *campaignMetrics) unexplainedGap(s campaignMetricSample, from, to int64) int64 {
	if s.lane == ProbeLane && (s.probe == directCanary || s.probe == ingressCanary) {
		return max(0, to-from)
	}
	spans := [][2]int64{}
	for _, f := range m.faults {
		probe := s
		probe.at = f.from
		probe.elapsed = f.from
		one := campaignMetrics{faults: []campaignImpairment{f}}
		if one.excluded(probe) {
			end := max(f.to, f.recovered, f.closed)
			if f.scenario == SocketLoss {
				end = max(f.to, f.recovered)
			}
			spans = append(spans, [2]int64{f.from, end})
		}
	}
	for _, w := range m.maintenance {
		if !w.closed || !w.command {
			continue
		}
		allowed := w.ref.Phase == intentFreeze && s.lane == MutationLane
		if w.ref.Phase != intentFreeze && w.observed {
			allowed = s.lane == ReadLane || s.lane == ResourceLane || s.lane == StreamLane || (s.lane == ProbeLane && (s.probe == LiveProbe || s.probe == ReadyProbe || s.probe == VersionProbe))
		}
		if allowed {
			spans = append(spans, [2]int64{w.from, w.to})
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	cursor, longest := from, int64(0)
	for _, span := range spans {
		a, b := max(from, span[0]), min(to, span[1])
		if b < a || b < cursor {
			continue
		}
		if a > cursor {
			longest = max(longest, a-cursor)
		}
		cursor = max(cursor, b)
	}
	return max(longest, to-cursor)
}

func (m *campaignMetrics) maintenanceExcluded(s campaignMetricSample) bool {
	if s.maintenance != nil {
		w := m.maintenance[*s.maintenance]
		return w != nil && w.ref.Phase == intentFreeze && w.closed && w.command && s.lane == MutationLane && s.status == "maintenance_paused" && s.at >= w.from && s.at <= w.to && s.captured >= w.from && s.captured <= w.to && s.captured-s.at <= int64(m.requestTimeout) && s.elapsed-s.at <= int64(m.requestTimeout)
	}
	for _, w := range m.maintenance {
		if w.ref.Phase == intentFreeze || !w.closed || !w.command || !w.observed || s.captured < w.from || s.captured > w.to {
			continue
		}
		if s.lane == ReadLane || s.lane == ResourceLane || s.lane == StreamLane || (s.lane == ProbeLane && (s.probe == LiveProbe || s.probe == ReadyProbe || s.probe == VersionProbe)) {
			return true
		}
	}
	return false
}

func temporaryHTTPFailure(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}
