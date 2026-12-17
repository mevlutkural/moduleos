package genesis

import "time"

type controllerJob struct {
	lane       ControllerLane
	at, budget time.Duration
	slot       uint64
	action     ScheduledAction
}
type controllerSchedule struct {
	duration                 time.Duration
	next                     map[ControllerLane]time.Duration
	busy                     map[ControllerLane]bool
	slots                    map[ControllerLane]uint64
	actions                  []ScheduledAction
	action                   int
	bursts                   [][2]time.Duration
	readCapacity, readActive int
}

func newControllerSchedule(duration time.Duration, actions []ScheduledAction) *controllerSchedule {
	return &controllerSchedule{duration: duration, next: map[ControllerLane]time.Duration{ReadLane: 0, ProbeLane: 0, MutationLane: time.Minute}, busy: map[ControllerLane]bool{}, slots: map[ControllerLane]uint64{}, actions: actions, bursts: [][2]time.Duration{{time.Hour, time.Hour + 10*time.Minute}, {23 * time.Hour, 23*time.Hour + 10*time.Minute}}}
}

// Advance is driven by elapsed monotonic time. Neither completion nor a fault
// shifts a future deadline. A blocked lane produces gaps instead of catch-up.
func (s *controllerSchedule) advance(now time.Duration) (jobs, gaps []controllerJob) {
	for _, lane := range []ControllerLane{ReadLane, ProbeLane, MutationLane, ResourceLane} {
		if _, exists := s.next[lane]; !exists {
			continue
		}
		for at := s.next[lane]; at < s.duration && at <= now; at = s.next[lane] {
			s.slots[lane]++
			job := controllerJob{lane: lane, at: at, slot: s.slots[lane]}
			interval := time.Second
			if lane == ProbeLane || lane == ResourceLane {
				interval = 5 * time.Second
			}
			if lane == MutationLane {
				interval = time.Minute
			}
			if lane == ReadLane {
				for _, window := range s.bursts {
					if at >= window[0] && at < window[1] {
						interval = 200 * time.Millisecond
					}
				}
			}
			s.next[lane] = at + interval
			busy := s.busy[lane]
			if lane == ReadLane && s.readCapacity > 1 {
				busy = s.readActive >= s.readCapacity
			}
			if now >= s.duration || now-at >= interval || busy {
				gaps = append(gaps, job)
			} else {
				s.busy[lane] = true
				if lane == ReadLane {
					s.readActive++
				}
				jobs = append(jobs, job)
			}
		}
	}
	for s.action < len(s.actions) && time.Duration(s.actions[s.action].AtNS) <= now {
		a := s.actions[s.action]
		s.action++
		job := controllerJob{lane: ScenarioLane, at: time.Duration(a.AtNS), budget: time.Duration(a.BudgetNS), slot: uint64(s.action), action: a}
		if now >= s.duration || now >= job.at+job.budget || s.busy[ScenarioLane] {
			gaps = append(gaps, job)
		} else {
			s.busy[ScenarioLane] = true
			jobs = append(jobs, job)
		}
	}
	return
}

func (s *controllerSchedule) finish(j controllerJob) {
	if j.lane == ReadLane {
		if s.readActive > 0 {
			s.readActive--
		}
		s.busy[j.lane] = s.readActive > 0
		return
	}
	s.busy[j.lane] = false
}
func (s *controllerSchedule) wake() time.Duration {
	at := s.duration
	for _, next := range s.next {
		if next < at {
			at = next
		}
	}
	if s.action < len(s.actions) && time.Duration(s.actions[s.action].AtNS) < at {
		at = time.Duration(s.actions[s.action].AtNS)
	}
	return at
}
