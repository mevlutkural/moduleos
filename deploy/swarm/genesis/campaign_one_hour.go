package genesis

import (
	"os"
	"runtime"
	"strings"
	"time"
)

// ControllerOneHour is the release run described in #65. It executes every
// case back to back between two equal steady windows and lasts at least one
// hour. It needs no prior rehearsal and can qualify on its own.
const (
	ControllerOneHour ControllerMode = "one-hour"
	oneHourSteady                    = 19 * time.Minute
	oneHourMinimum                   = time.Hour
	oneHourPass       Outcome        = "one_hour_pass"
)

// eventDriven modes start each case after the previous one finished instead of
// at an absolute offset.
func (m ControllerMode) eventDriven() bool {
	return m == ControllerFastRehearsal || m == ControllerOneHour
}

// steadyWindow is the length of the compared early and late windows.
func (m ControllerMode) steadyWindow() time.Duration {
	switch m {
	case ControllerOneHour:
		return oneHourSteady
	case ControllerCampaign:
		return 2 * time.Hour
	}
	return fastSteady
}

// closingWindow returns the late window of an event-driven run from the
// recorded completion of its last case. A short one-hour run is extended.
func closingWindow(mode ControllerMode, finished int64) (start, end time.Duration) {
	start = fastNext(finished)
	end = start + mode.steadyWindow()
	if mode == ControllerOneHour {
		end = max(end, oneHourMinimum)
	}
	return start, end
}

// closingCeiling is the longest closing window the mode can still announce.
func closingCeiling(mode ControllerMode) time.Duration {
	if mode == ControllerOneHour {
		return oneHourMinimum - oneHourSteady
	}
	return mode.steadyWindow()
}

// shortestRun is the least duration an event-driven run can attest.
func shortestRun(mode ControllerMode, onTarget bool) time.Duration {
	slots, _ := fullCampaignSlots(mode, onTarget)
	shortest := 2*mode.steadyWindow() + time.Duration(len(slots))*fastSettle
	if mode == ControllerOneHour {
		shortest = max(shortest, oneHourMinimum)
	}
	return shortest
}

// omittedScenarios lists the cases a run cannot contain. A controller on the
// target cannot observe that target's reboot, so the case is not executed and
// every record of the run says so. It is never reported as passed.
func omittedScenarios(onTarget bool) []ScenarioID {
	if onTarget {
		return []ScenarioID{Reboot}
	}
	return nil
}

func omitted(onTarget bool, id ScenarioID) bool {
	for _, v := range omittedScenarios(onTarget) {
		if v == id {
			return true
		}
	}
	return false
}

func sameScenarios(a, b []ScenarioID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// controllerOnTarget is frozen in the private guard, so it is bound into the
// scope of every signed receipt.
func (g LabGuard) controllerOnTarget() bool {
	return g.Faults != nil && g.Faults.ControllerOnTarget
}

// placementAllowed fixes the placement per mode and platform. No input can
// skip the reboot on arm64 or in another mode.
func placementAllowed(mode ControllerMode, g LabGuard) bool {
	return g.controllerOnTarget() == (mode == ControllerOneHour && g.Platform == LinuxAMD64)
}

// toolRole names the frozen executable for the controller or witness.
func toolRole(tool string, g LabGuard) string {
	if g.controllerOnTarget() {
		return tool + "-" + string(g.Platform)
	}
	return tool
}

// Controller and witness run as these units when they are on the target.
const (
	ControllerUnit = "moduleos-genesis-controller.service"
	WitnessUnit    = "moduleos-genesis-witness.service"
)

// placementMatches compares a local host identity with the guard. A partial
// match is neither placement.
func placementMatches(g LabGuard, goos, name, machine string) bool {
	if g.NativeHost == nil || name == "" {
		return false
	}
	sameName := name == g.NativeHost.Name
	if goos != "linux" {
		return !g.controllerOnTarget() && !sameName
	}
	if machine == "" {
		return false
	}
	sameMachine := hashLab([]byte(machine)) == g.NativeHost.Machine
	return sameName == sameMachine && sameName == g.controllerOnTarget()
}

// runningPlacement checks the actual host, and on the target also that this
// process is the supervised unit rather than a child of an operator session.
func runningPlacement(g LabGuard, unit string) bool {
	name, err := os.Hostname()
	if err != nil {
		return false
	}
	machine := ""
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/etc/machine-id")
		if err != nil {
			return false
		}
		machine = strings.TrimSpace(string(data))
	}
	if !placementMatches(g, runtime.GOOS, name, machine) {
		return false
	}
	if !g.controllerOnTarget() {
		return true
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	return err == nil && cgroupUnit(string(data), unit)
}

func cgroupUnit(cgroup, unit string) bool {
	for _, line := range strings.Split(strings.TrimSpace(cgroup), "\n") {
		if strings.HasSuffix(line, "/"+unit) {
			return true
		}
	}
	return false
}
