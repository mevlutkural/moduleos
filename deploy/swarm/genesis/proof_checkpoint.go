package genesis

import "strings"

// The checkpoint input is the actual private witness configuration, not a
// filename-shaped declaration. The signed challenge additionally verifies the
// running collector/scope/key. A separate forwarded agent origin keeps its
// reversal channel independent of the controller's own forwarding process.
func verifyCheckpointConfig(i CampaignInputs, mode ControllerMode) bool {
	data, e := privateLabRead(i.CheckpointJournal, 8192)
	var c WitnessConfig
	if e != nil || decodeLab(data, &c) != nil || c.Schema != WitnessVersion || (!c.Mode.Integrated()) || (mode != ControllerPreflight && c.Mode != mode) {
		return false
	}
	g, e := LoadLabGuard(c.GuardFile)
	if e != nil || nativeScope(g) != nativeScope(i.Guard) {
		return false
	}
	origin, e := ObserverBase(c.AgentBase)
	// On the target both processes reach the agent directly; there is no
	// forwarding process whose failure the reversal channel must survive.
	if e != nil || !g.controllerOnTarget() && origin == strings.TrimRight(i.LabBase, "/") {
		return false
	}
	if !labNoSymlinkDirectory(c.StateDir, true) || withinPath("/tmp", c.StateDir) || withinPath("/run", c.StateDir) || withinPath("/dev/shm", c.StateDir) {
		return false
	}
	a, e := CredentialFile(c.AgentKeyFile)
	if e != nil || a.value != i.LabKey.value {
		return false
	}
	w, e := CredentialFile(c.AuthKeyFile)
	return e == nil && w.value == i.WitnessKey.value
}
