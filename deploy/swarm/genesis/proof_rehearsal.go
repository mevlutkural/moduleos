package genesis

import (
	"bufio"
	"encoding/json"
	"os"
)

func sameRehearsalProfile(a, b LabGuard) bool {
	if !a.validate() || !b.validate() || a.RunID == b.RunID || a.Faults == nil || b.Faults == nil || a.NativeHost == nil || b.NativeHost == nil {
		return false
	}
	return a.Source == b.Source && a.Platform == b.Platform && a.EngineID == b.EngineID && a.ControlServiceID == b.ControlServiceID && a.NativeHost.Machine == b.NativeHost.Machine && a.CandidateConfig == b.CandidateConfig && imageDigest(a.CandidateReference) == imageDigest(b.CandidateReference) && a.FixtureA == b.FixtureA && a.FixtureB == b.FixtureB && a.FixtureConfigA == b.FixtureConfigA && a.FixtureConfigB == b.FixtureConfigB && a.SSEGlobal == b.SSEGlobal && a.SSEPerApp == b.SSEPerApp && a.Faults.UncachedImage == b.Faults.UncachedImage && a.Faults.UncachedConfig == b.Faults.UncachedConfig && a.Faults.DiskMaxBytes == b.Faults.DiskMaxBytes && a.Faults.SchemaVersion == b.Faults.SchemaVersion && a.Faults.AgentPublic == b.Faults.AgentPublic && a.Faults.WitnessPublic == b.Faults.WitnessPublic
}

// An independently re-read, complete real rehearsal is mandatory before the
// real campaign. A summary/pass file, short run or legacy soak is not accepted.
func verifyPriorRehearsal(i CampaignInputs, candidate VerifiedCandidate) bool {
	g, e := LoadLabGuard(i.RehearsalGuard)
	if e != nil || !sameRehearsalProfile(g, i.Guard) {
		return false
	}
	s, e := os.Lstat(i.RehearsalEvidence)
	if e != nil || !s.Mode().IsRegular() || s.Size() <= 0 || s.Size() > MaxCampaignEvidence || s.Mode().Perm()&0077 != 0 {
		return false
	}
	f, e := os.Open(i.RehearsalEvidence)
	if e != nil {
		return false
	}
	defer f.Close()
	actual, e := f.Stat()
	if e != nil || !os.SameFile(s, actual) {
		return false
	}
	bundle := i.RehearsalBundle
	if bundle == "" {
		bundle = i.CandidateBundle
	}
	// The first canonical manifest identifies the mode. The complete reader
	// independently verifies its signature and all schedule rules.
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 65536)
	var first CampaignEvent
	if !scan.Scan() || decodeLab(scan.Bytes(), &first) != nil || first.Manifest == nil {
		return false
	}
	if first.Manifest.OnHostLanes != i.OnHostLanes {
		return false
	}
	mode := first.Manifest.Mode
	if mode != ControllerFastRehearsal && mode != ControllerFullRehearsal {
		return false
	}
	if _, e = f.Seek(0, 0); e != nil {
		return false
	}
	r := VerifyCompleteCampaignEvidence(f, g, mode, bundle, i.ProofTrust)
	subject, _ := json.Marshal(candidate.Subject)
	after, e := f.Stat()
	return e == nil && after.Size() == s.Size() && after.ModTime() == s.ModTime() && (r.End == "full_rehearsal_verified_not_qualified" || r.End == "fast_rehearsal_verified_not_qualified") && r.CandidateSubject == hashLab(subject) && r.Configuration == candidate.Configuration
}
