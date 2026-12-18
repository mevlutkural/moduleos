package genesis

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"strings"
	"time"
)

func proofTimeFresh(at, measured time.Time) bool {
	return !measured.IsZero() && !measured.After(at.Add(5*time.Minute)) && at.Sub(measured) <= 24*time.Hour
}

func (f *proofFiles) assurance(a AssuranceProof, s CandidateProof, t ProofTrust, at time.Time) (time.Time, error) {
	issued, e := time.Parse(time.RFC3339Nano, a.IssuedUTC)
	if e != nil || !proofTimeFresh(at, issued) || a.Schema != ProofVersion || a.Kind != "assurance" || a.Source != s.Source || a.Index != s.Index.Digest || len(a.Images) != 2 {
		return time.Time{}, proofError()
	}
	b, e := f.read(a.CI, 2<<20)
	if e != nil {
		return time.Time{}, e
	}
	var ci struct {
		HeadSHA    string `json:"head_sha"`
		Conclusion string `json:"conclusion"`
		Status     string `json:"status"`
		ID         int64  `json:"id"`
		Path       string `json:"path"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if rawProofJSON(b, &ci) != nil || ci.HeadSHA != s.Source || ci.Conclusion != "success" || ci.Status != "completed" || ci.ID <= 0 || ci.Path != ".github/workflows/ci.yml" || ci.Repository.FullName != "mevlutkural/moduleos" {
		return time.Time{}, proofError()
	}
	_, tree, e := f.scanSnapshot(s)
	scans := govulnScans(a, issued)
	if e != nil || len(scans) == 0 {
		return time.Time{}, proofError()
	}
	var scanned time.Time // the oldest scan decides the freshness
	advisories := map[string]bool{}
	for target, scan := range scans {
		b, e = f.read(scan.Report, 8<<20)
		if e != nil {
			return time.Time{}, proofError()
		}
		modules, e := govulnModules(b)
		if e != nil {
			return time.Time{}, proofError()
		}
		maps.Copy(advisories, modules)
		b, e = f.read(scan.Execution, 16384)
		var execution GovulnExecution
		if e != nil || decodeLab(b, &execution) != nil || execution.Target != target || !validGovulnExecution(execution, s, scan.Report, tree, issued, at) {
			return time.Time{}, proofError()
		}
		finished, _ := time.Parse(time.RFC3339Nano, execution.FinishedUTC)
		if scanned.IsZero() || finished.Before(scanned) {
			scanned = finished
		}
	}
	// An advisory may concern one platform only. The list discloses all of them.
	if !disclosedExactly(advisories, a.ModuleAdvisories) {
		return time.Time{}, proofError()
	}
	b, e = f.read(a.Gitleaks, 8<<20)
	var leaks []json.RawMessage
	if e != nil || rawProofJSON(b, &leaks) != nil || leaks == nil || len(leaks) != 0 {
		return time.Time{}, proofError()
	}
	notices, e := f.read(a.Notices, 8<<20)
	if e != nil || len(bytes.TrimSpace(notices)) == 0 {
		return time.Time{}, proofError()
	}
	b, e = f.read(a.SourceSBOM, 8<<20)
	if e != nil || verifySPDXBound(b, notices, s.SourceArchive.Digest) != nil {
		return time.Time{}, proofError()
	}
	seen := map[Platform]bool{}
	for _, image := range a.Images {
		p, ok := platformCandidate(s, image.Platform)
		if !ok || seen[image.Platform] {
			return time.Time{}, proofError()
		}
		seen[image.Platform] = true
		b, e = f.read(image.Scan, 8<<20)
		if e != nil || verifyTrivyJSON(b, p) != nil {
			return time.Time{}, proofError()
		}
		b, e = f.read(image.SBOM, 8<<20)
		if e != nil || verifySPDXBound(b, notices, p.Manifest.Digest, p.Config.Digest) != nil {
			return time.Time{}, proofError()
		}
	}
	b, e = f.read(a.Provenance, 2<<20)
	if e != nil || verifyProvenance(b, s, t) != nil {
		return time.Time{}, proofError()
	}
	return scanned, nil
}

// govulnModules returns the module-only advisories of one complete report. Any
// finding in a used package or symbol refuses the report.
func govulnModules(b []byte) (map[string]bool, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	modules := map[string]bool{}
	config, scanned := false, false
	sbomSeen := false
	var goVersion string
	messages := 0
	for {
		var raw json.RawMessage
		e := d.Decode(&raw)
		if e == io.EOF {
			break
		}
		if e != nil || messages >= 20000 {
			return nil, proofError()
		}
		messages++
		var msg map[string]json.RawMessage
		if rawProofJSON(raw, &msg) != nil || len(msg) != 1 {
			return nil, proofError()
		}
		for kind, value := range msg {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, proofError()
			}
			switch kind {
			case "config":
				var c struct {
					Protocol       string `json:"protocol_version"`
					Mode           string `json:"scan_mode"`
					ScannerName    string `json:"scanner_name"`
					ScannerVersion string `json:"scanner_version"`
					ScanLevel      string `json:"scan_level"`
					GoVersion      string `json:"go_version"`
				}
				if config || rawProofJSON(value, &c) != nil || c.Protocol != "v1.0.0" || c.Mode != "source" || c.ScannerName != "govulncheck" || c.ScannerVersion != "v1.1.4" || c.ScanLevel != "symbol" || c.GoVersion == "" {
					return nil, proofError()
				}
				config = true
				goVersion = c.GoVersion
			case "progress":
				var p struct {
					Message string `json:"message"`
				}
				if rawProofJSON(value, &p) != nil {
					return nil, proofError()
				}
				if !config || !sbomSeen {
					return nil, proofError()
				}
				if p.Message == "Checking the code against the vulnerabilities..." {
					scanned = true
				}
			case "SBOM":
				var sbom struct {
					GoVersion string   `json:"go_version"`
					Roots     []string `json:"roots"`
					Modules   []struct {
						Path string `json:"path"`
					} `json:"modules"`
				}
				if !config || sbomSeen || rawProofJSON(value, &sbom) != nil || sbom.GoVersion != goVersion || len(sbom.Modules) == 0 || len(sbom.Modules) > 2048 {
					return nil, proofError()
				}
				root := false
				for _, module := range sbom.Modules {
					if module.Path == "github.com/mevlutkural/moduleos" {
						root = true
					}
				}
				if !root {
					return nil, proofError()
				}
				roots := map[string]bool{}
				for _, path := range sbom.Roots {
					if roots[path] || !strings.HasPrefix(path, "github.com/mevlutkural/moduleos/") {
						return nil, proofError()
					}
					roots[path] = true
				}
				for _, path := range requiredGovulnRoots() {
					if !roots[path] {
						return nil, proofError()
					}
				}
				sbomSeen = true
			case "finding":
				if !scanned {
					return nil, proofError()
				}
				var finding struct {
					OSV   string `json:"osv"`
					Trace []struct {
						Module   string `json:"module"`
						Package  string `json:"package"`
						Function string `json:"function"`
					} `json:"trace"`
				}
				if rawProofJSON(value, &finding) != nil || !strings.HasPrefix(finding.OSV, "GO-") || len(finding.Trace) == 0 {
					return nil, proofError()
				}
				for _, frame := range finding.Trace {
					if frame.Function != "" || frame.Package != "" {
						return nil, proofError()
					}
				}
				modules[finding.OSV] = true
			case "osv": // advisory metadata is signed raw evidence; findings determine reachability
				var osv map[string]json.RawMessage
				if rawProofJSON(value, &osv) != nil || len(osv) == 0 {
					return nil, proofError()
				}
			default:
				return nil, proofError()
			}
		}
	}
	if !config || !scanned || !sbomSeen {
		return nil, proofError()
	}
	return modules, nil
}

func disclosedExactly(modules map[string]bool, disclosed []string) bool {
	seen := map[string]bool{}
	for _, id := range disclosed {
		if !modules[id] || seen[id] {
			return false
		}
		seen[id] = true
	}
	return len(seen) == len(modules)
}

func verifyTrivyJSON(b []byte, p CandidatePlatform) error {
	var r struct {
		Schema   int    `json:"SchemaVersion"`
		Artifact string `json:"ArtifactName"`
		Type     string `json:"ArtifactType"`
		Metadata struct {
			ImageID     string   `json:"ImageID"`
			RepoDigests []string `json:"RepoDigests"`
		} `json:"Metadata"`
		Results []struct {
			Target          string `json:"Target"`
			Class           string `json:"Class"`
			Type            string `json:"Type"`
			Vulnerabilities []struct {
				Severity string `json:"Severity"`
			} `json:"Vulnerabilities"`
		} `json:"Results"`
	}
	if rawProofJSON(b, &r) != nil || r.Schema != 2 || r.Type != "container_image" || r.Metadata.ImageID != p.Config.Digest || len(r.Results) == 0 {
		return proofError()
	}
	bound := strings.HasSuffix(r.Artifact, "@"+p.Manifest.Digest)
	for _, ref := range r.Metadata.RepoDigests {
		bound = bound || strings.HasSuffix(ref, "@"+p.Manifest.Digest)
	}
	if !bound {
		return proofError()
	}
	vulnerabilityScanned := false
	for _, result := range r.Results {
		if result.Target == "" || result.Class == "" {
			return proofError()
		}
		if (result.Class == "os-pkgs" || result.Class == "lang-pkgs") && result.Type != "" {
			vulnerabilityScanned = true
		}
		for _, v := range result.Vulnerabilities {
			if v.Severity != "LOW" && v.Severity != "MEDIUM" && v.Severity != "NEGLIGIBLE" {
				return proofError()
			}
		}
	}
	if !vulnerabilityScanned {
		return proofError()
	}
	return nil
}

// The exact production entrypoints and their maintained layers must be scan
// roots, not merely transitive modules in an unrelated single-package scan.
// Harness roots are also required because these tools own fault/evidence safety.
func requiredGovulnRoots() []string {
	paths := []string{}
	for _, p := range []string{"cmd/moduleosd", "cmd/moduleosd-container", "internal/api", "internal/api/apiresponse", "internal/api/handler", "internal/api/middleware", "internal/app", "internal/banner", "internal/bootstrap", "internal/buildinfo", "internal/config", "internal/containerinit", "internal/daemon", "internal/logger", "internal/reconciler", "internal/store", "internal/swarm", "internal/watcher"} {
		paths = append(paths, "github.com/mevlutkural/moduleos/apps/control-plane/"+p)
	}
	for _, p := range []string{"", "/cmd/controller", "/cmd/evidence", "/cmd/lab-agent", "/cmd/observer", "/cmd/proof", "/cmd/replay", "/cmd/scenarios", "/cmd/witness", "/fixture"} {
		paths = append(paths, "github.com/mevlutkural/moduleos/deploy/swarm/genesis"+p)
	}
	return paths
}

func verifySPDX(b, notices []byte) error {
	var d struct {
		Version   string `json:"spdxVersion"`
		ID        string `json:"SPDXID"`
		License   string `json:"dataLicense"`
		Namespace string `json:"documentNamespace"`
		Creation  struct {
			Creators []string `json:"creators"`
		} `json:"creationInfo"`
		Packages []struct {
			ID        string `json:"SPDXID"`
			Name      string `json:"name"`
			Version   string `json:"versionInfo"`
			Declared  string `json:"licenseDeclared"`
			Concluded string `json:"licenseConcluded"`
		} `json:"packages"`
	}
	if rawProofJSON(b, &d) != nil || d.Version != "SPDX-2.3" || d.ID != "SPDXRef-DOCUMENT" || d.License != "CC0-1.0" || d.Namespace == "" || len(d.Creation.Creators) == 0 || len(d.Packages) == 0 {
		return proofError()
	}
	seen := map[string]bool{}
	for _, p := range d.Packages {
		license := p.Concluded
		if license == "" || license == "NOASSERTION" {
			license = p.Declared
		}
		if p.ID == "" || seen[p.ID] || p.Name == "" || p.Version == "" || license == "" || license == "NOASSERTION" || license == "NONE" || !bytes.Contains(notices, []byte(p.Name)) || !bytes.Contains(notices, []byte(license)) {
			return proofError()
		}
		seen[p.ID] = true
	}
	return nil
}

// SPDX's described root package must carry the actual subject checksum.
// An unrelated, otherwise valid inventory is not an SBOM for this candidate.
func verifySPDXBound(b, notices []byte, subjects ...string) error {
	if verifySPDX(b, notices) != nil {
		return proofError()
	}
	var d struct {
		Describes []string `json:"documentDescribes"`
		Packages  []struct {
			ID        string `json:"SPDXID"`
			Checksums []struct {
				Algorithm string `json:"algorithm"`
				Value     string `json:"checksumValue"`
			} `json:"checksums"`
		} `json:"packages"`
	}
	if rawProofJSON(b, &d) != nil || len(d.Describes) == 0 {
		return proofError()
	}
	for _, id := range d.Describes {
		for _, p := range d.Packages {
			if p.ID != id {
				continue
			}
			for _, sum := range p.Checksums {
				if sum.Algorithm != "SHA256" {
					continue
				}
				for _, subject := range subjects {
					if "sha256:"+sum.Value == subject {
						return nil
					}
				}
			}
		}
	}
	return proofError()
}

func verifyProvenance(b []byte, s CandidateProof, t ProofTrust) error {
	var p struct {
		Type          string `json:"_type"`
		PredicateType string `json:"predicateType"`
		Subject       []struct {
			Name   string            `json:"name"`
			Digest map[string]string `json:"digest"`
		} `json:"subject"`
		Predicate struct {
			BuildDefinition struct {
				BuildType string `json:"buildType"`
				Resolved  []struct {
					URI    string            `json:"uri"`
					Digest map[string]string `json:"digest"`
				} `json:"resolvedDependencies"`
			} `json:"buildDefinition"`
			RunDetails struct {
				Builder struct {
					ID string `json:"id"`
				} `json:"builder"`
				Metadata struct {
					Invocation string `json:"invocationId"`
					Started    string `json:"startedOn"`
					Finished   string `json:"finishedOn"`
				} `json:"metadata"`
			} `json:"runDetails"`
		} `json:"predicate"`
	}
	if rawProofJSON(b, &p) != nil || p.Type != "https://in-toto.io/Statement/v1" || p.PredicateType != "https://slsa.dev/provenance/v1" || p.Predicate.RunDetails.Builder.ID != t.Builder || p.Predicate.BuildDefinition.BuildType == "" || p.Predicate.RunDetails.Metadata.Invocation == "" {
		return proofError()
	}
	start, e := time.Parse(time.RFC3339Nano, p.Predicate.RunDetails.Metadata.Started)
	finish, e2 := time.Parse(time.RFC3339Nano, p.Predicate.RunDetails.Metadata.Finished)
	if e != nil || e2 != nil || finish.Before(start) {
		return proofError()
	}
	bound := false
	for _, d := range p.Predicate.BuildDefinition.Resolved {
		if (d.URI == "git+https://github.com/mevlutkural/moduleos" || d.URI == "https://github.com/mevlutkural/moduleos") && d.Digest["gitCommit"] == s.Source {
			bound = true
		}
	}
	if !bound {
		return proofError()
	}
	want := map[string]bool{s.Index.Digest: false, s.SourceArchive.Digest: false, s.HarnessSource.Digest: false}
	for _, tool := range s.Tools {
		want[tool.Digest] = false
	}
	for _, a := range s.Assets {
		want[a.Digest] = false
	}
	for _, x := range s.Platforms {
		want[x.Manifest.Digest] = false
	}
	for _, x := range p.Subject {
		hash := "sha256:" + x.Digest["sha256"]
		if _, ok := want[hash]; ok {
			want[hash] = true
		}
	}
	for _, ok := range want {
		if !ok {
			return proofError()
		}
	}
	return nil
}
