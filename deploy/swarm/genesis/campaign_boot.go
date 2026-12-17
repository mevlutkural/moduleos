package genesis

import "time"

// The current boot epoch is advanced only by a completed signed reboot case,
// including the unchanged before/after durable state. Observing a new boot in
// a resource sample is not authority to adopt it.
type metricReboot struct {
	prepared                     *NativeReceipt
	committed                    *NativeReceipt
	injected, restored, promoted bool
	before, after                map[string]*StateReceipt
	boots                        map[string]bool
	firstNewUTC                  time.Time
	lastOldUTC                   time.Time
}

func (m *campaignMetrics) observeReboot(e CampaignEvent) {
	if e.Scenario != Reboot {
		return
	}
	if n := e.Native; n != nil {
		if n.Operation == NativePrepare {
			if m.reboot != nil || m.baseBoot == "" || n.OriginalBoot != m.baseBoot {
				m.invalid = true
				return
			}
			copy := *n
			m.reboot = &metricReboot{prepared: &copy, before: map[string]*StateReceipt{}, after: map[string]*StateReceipt{}, boots: map[string]bool{}}
		}
		if r := m.reboot; r != nil {
			if n.Lease != r.prepared.Lease || n.OriginalBoot != r.prepared.OriginalBoot {
				m.invalid = true
				return
			}
			if n.Operation == NativeInject {
				r.injected = n.Injected
			}
			if n.Operation == NativeCommit {
				if !r.injected || !r.restored || !n.Restored || n.Stage != "committed" || n.Observation == nil || n.CurrentBoot == n.OriginalBoot || n.Observation.Boot != n.CurrentBoot {
					m.invalid = true
					return
				}
				copy := *n
				r.committed = &copy
			}
		}
	}
	r := m.reboot
	if r == nil {
		return
	}
	if e.Fault != nil && e.Fault.Phase == Restoration && e.Fault.Native != nil {
		r.restored = e.Fault.Native.Restored
	}
	if s := e.State; s != nil {
		target := r.before
		if s.Stage == "after" {
			target = r.after
		} else if s.Stage != "before" {
			m.invalid = true
			return
		}
		if target[s.Application] != nil {
			m.invalid = true
			return
		}
		target[s.Application] = s
	}
	if e.Type != "recovery_verified" {
		return
	}
	if r.promoted || r.committed == nil || len(r.before) != 13 || len(r.after) != 13 || r.firstNewUTC.IsZero() || r.lastOldUTC.IsZero() {
		m.invalid = true
		return
	}
	boot := r.committed.CurrentBoot
	if !r.firstNewUTC.IsZero() && !r.lastOldUTC.Before(r.firstNewUTC) {
		m.invalid = true
		return
	}
	for value := range r.boots {
		if value != boot {
			m.invalid = true
			return
		}
	}
	for name, x := range r.before {
		y := r.after[name]
		if y == nil || x.ID != y.ID || x.Project != y.Project || x.Generation != y.Generation || x.Observed != x.Generation || y.Observed != y.Generation || x.Replicas != y.Replicas || x.Image != y.Image || x.Intent != y.Intent || x.History != y.History || x.Runtime == nil || y.Runtime == nil || x.Runtime.Observation.Spec == "" || x.Runtime.Observation.Spec != y.Runtime.Observation.Spec || x.Runtime.Observation.Boot != r.prepared.OriginalBoot || y.Runtime.Observation.Boot != boot || !sameControl(y.Runtime.Observation, *r.committed.Observation) {
			m.invalid = true
			return
		}
	}
	m.baseBoot = boot
	r.promoted = true
}

func (m *campaignMetrics) checkBoot(boot string, scenario ScenarioID) {
	m.checkBootAt(boot, scenario, "")
}
func (m *campaignMetrics) checkNativeBoot(n *NativeReceipt, scenario ScenarioID) {
	key := hashLab(n.canonical())
	if m.nativeBootReceipts[key] {
		return
	}
	m.nativeBootReceipts[key] = true
	utc := ""
	if n.Observation != nil {
		utc = n.Observation.ObservedUTC
		if (n.Scenario != "" || n.CurrentBoot != "") && n.CurrentBoot != n.Observation.Boot {
			m.invalid = true
		}
		m.checkBootAt(n.Observation.Boot, scenario, utc)
	}
	if n.CurrentBoot != "" {
		m.checkBootAt(n.CurrentBoot, scenario, utc)
	}
}
func (m *campaignMetrics) checkBootAt(boot string, scenario ScenarioID, observedUTC string) {
	if m.baseBoot == "" || boot == "" {
		return
	}
	r := m.reboot
	if r != nil && r.promoted && boot == m.baseBoot {
		if at, err := time.Parse(time.RFC3339Nano, observedUTC); err == nil && (r.firstNewUTC.IsZero() || at.Before(r.firstNewUTC)) {
			r.firstNewUTC = at
		}
		if !r.firstNewUTC.IsZero() && !r.lastOldUTC.Before(r.firstNewUTC) {
			m.invalid = true
		}
	}
	if boot == m.baseBoot {
		if r != nil && !r.promoted {
			if at, err := time.Parse(time.RFC3339Nano, observedUTC); err == nil && at.After(r.lastOldUTC) {
				r.lastOldUTC = at
			}
		}
		if r != nil && !r.promoted && len(r.boots) > 0 {
			at, err := time.Parse(time.RFC3339Nano, observedUTC)
			if err != nil || (!r.firstNewUTC.IsZero() && !at.Before(r.firstNewUTC)) {
				m.invalid = true
			}
		}
		return
	}
	if r != nil && !r.promoted && r.injected && (scenario == "" || scenario == Reboot) {
		r.boots[boot] = true
		if len(r.boots) > 1 {
			m.invalid = true
		}
		if at, err := time.Parse(time.RFC3339Nano, observedUTC); err == nil && (r.firstNewUTC.IsZero() || at.Before(r.firstNewUTC)) {
			r.firstNewUTC = at
		}
		if !r.firstNewUTC.IsZero() && !r.lastOldUTC.Before(r.firstNewUTC) {
			m.invalid = true
		}
		return
	}
	m.invalid = true
}
