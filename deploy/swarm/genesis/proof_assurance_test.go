package genesis

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testGovulnReport() string {
	roots, _ := json.Marshal(requiredGovulnRoots())
	return `{"config":{"protocol_version":"v1.0.0","scan_mode":"source","scanner_name":"govulncheck","scanner_version":"v1.1.4","scan_level":"symbol","go_version":"go1.26.12"}}` + "\n" + `{"SBOM":{"go_version":"go1.26.12","roots":` + string(roots) + `,"modules":[{"path":"github.com/mevlutkural/moduleos"}]}}` + "\n" + `{"progress":{"message":"Checking the code against the vulnerabilities..."}}` + "\n"
}

func TestRawGovulnSourceAndFindingLevelsFailClosed(t *testing.T) {
	base := testGovulnReport()
	if verifyGovulnJSON([]byte(base), nil) != nil {
		t.Fatal("valid raw source scan rejected")
	}
	module := `{"finding":{"osv":"GO-2026-5932","trace":[{"module":"golang.org/x/crypto","version":"v0.58.0"}]}}` + "\n"
	if verifyGovulnJSON([]byte(base+module), []string{"GO-2026-5932"}) != nil {
		t.Fatal("disclosed module-only finding")
	}
	for _, bad := range []string{strings.Replace(base, `"source"`, `"binary"`, 1), strings.Replace(base, `"symbol"`, `"module"`, 1), strings.Replace(base, "github.com/mevlutkural/moduleos", "example.test/unrelated", 1), strings.Replace(base, `"v1.1.4"`, `"unknown"`, 1), base + strings.Replace(module, `"module":`, `"package":"example.test/reachable", "module":`, 1), base + strings.Replace(module, `"module":`, `"function":"Reachable", "module":`, 1), base + `{"progress":null}`, base[:len(base)-4], `{"config":{}}`} {
		if verifyGovulnJSON([]byte(bad), []string{"GO-2026-5932"}) == nil {
			t.Fatal("unsafe/incomplete scan accepted")
		}
	}
	if verifyGovulnJSON([]byte(base+module), nil) == nil || verifyGovulnJSON([]byte(base), []string{"GO-2026-5932"}) == nil {
		t.Fatal("advisory mismatch hidden")
	}
	for _, bad := range []string{strings.Replace(base, requiredGovulnRoots()[0], "github.com/mevlutkural/moduleos/unrelated", 1), strings.Replace(base, `"roots":[`, `"omitted_roots":[`, 1), strings.Replace(base, "Checking the code against the vulnerabilities...", "Fetching vulnerabilities from the database...", 1)} {
		if verifyGovulnJSON([]byte(bad), nil) == nil {
			t.Fatal("incomplete scope or scan accepted")
		}
	}
}

func TestSignedAssuranceDoesNotRescueWrongUnderlyingReports(t *testing.T) {
	for _, mode := range []string{"bad-ci-source", "bad-ci-conclusion", "leak", "null-leak-report", "unrelated-sbom", "vulnerable-image", "wrong-image", "missing-provenance", "invalid-license", "unsigned-assurance", "missing-execution", "incomplete-scan", "different-scan", "no-vulnerability-results"} {
		t.Run(mode, func(t *testing.T) {
			m := newProofModel(t)
			switch mode {
			case "missing-execution":
				m.a.GovulnExecution = ProofAsset{}
			case "incomplete-scan", "different-scan":
				v := m.execution(t, 1)
				if mode == "different-scan" {
					*v.ExitCode = 0
					v.Stdout.Digest = testDigest("other-report")
				}
				m.a.GovulnExecution = m.json(t, v)
			case "no-vulnerability-results":
				p := m.s.Platforms[0]
				m.a.Images[0].Scan = m.json(t, map[string]any{"SchemaVersion": 2, "ArtifactName": "candidate@" + p.Manifest.Digest, "ArtifactType": "container_image", "Metadata": map[string]string{"ImageID": p.Config.Digest}, "Results": []any{map[string]string{"Target": "unrelated-license", "Class": "license", "Type": "license"}}})
			case "bad-ci-source", "bad-ci-conclusion":
				ci := map[string]any{"head_sha": m.g.Source, "conclusion": "success", "status": "completed", "id": 1, "path": ".github/workflows/ci.yml", "repository": map[string]string{"full_name": "mevlutkural/moduleos"}}
				if mode == "bad-ci-source" {
					ci["head_sha"] = strings.Repeat("b", 40)
				} else {
					ci["conclusion"] = "failure"
				}
				m.a.CI = m.json(t, ci)
			case "leak":
				m.a.Gitleaks = m.asset(t, []byte(`[{"RuleID":"generic"}]`))
			case "null-leak-report":
				m.a.Gitleaks = m.asset(t, []byte(`null`))
			case "unrelated-sbom":
				m.a.Images[0].SBOM = m.a.SourceSBOM
			case "invalid-license":
				m.a.Notices = m.asset(t, []byte("missing third party attribution"))
			case "vulnerable-image", "wrong-image":
				p := m.s.Platforms[0]
				report := map[string]any{"SchemaVersion": 2, "ArtifactName": "candidate@" + p.Manifest.Digest, "ArtifactType": "container_image", "Metadata": map[string]any{"ImageID": p.Config.Digest}, "Results": []any{map[string]any{"Target": "actual-package-inventory", "Class": "os-pkgs", "Vulnerabilities": []any{map[string]string{"Severity": "CRITICAL"}}}}}
				if mode == "wrong-image" {
					report["Metadata"] = map[string]string{"ImageID": testDigest("other-image")}
				}
				m.a.Images[0].Scan = m.json(t, report)
			case "missing-provenance":
				m.a.Provenance = m.json(t, map[string]any{"_type": "https://in-toto.io/Statement/v1", "predicateType": "https://slsa.dev/provenance/v1"})
			}
			m.b.Assurance = signProof(m.a, m.keys["assurance"])
			if mode == "unsigned-assurance" {
				m.b.Assurance.Signatures = nil
			}
			m.save(t)
			if _, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, m.s.Build, m.at); e == nil {
				t.Fatal("signed report declaration bypassed actual evidence")
			}
		})
	}
}

func TestActualGovulnCollectorRefusesMissingInvalidAndCancelledInputs(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if _, e := CaptureGovulncheck(ctx, "/missing", "/missing", "/missing", "/missing", LinuxAMD64); e == nil {
		t.Fatal("cancelled collector accepted")
	}
	if _, e := CaptureGovulncheck(context.Background(), "/missing", "/missing", "/bin/sh", t.TempDir(), LinuxAMD64); e == nil {
		t.Fatal("arbitrary command accepted")
	}
	b := &proofOutput{limit: 4}
	if n, e := b.Write([]byte("12345")); n != 0 || e == nil || b.data.Len() != 0 {
		t.Fatal("scanner bound bypass")
	}
}

func TestProofWireRejectsUnknownDuplicateLegacyAndNull(t *testing.T) {
	m := newProofModel(t)
	data, _ := json.Marshal(m.b)
	for _, b := range []string{strings.Replace(string(data), `"schema":`, `"SCHEMA":`, 1), strings.Replace(string(data), `"schema":`, `"unexpected":true,"schema":`, 1), strings.Replace(string(data), `"schema":`, `"schema":"duplicate","schema":`, 1), `null`, string(data) + `{}`} {
		var v ProofBundle
		if decodeLab([]byte(b), &v) == nil {
			t.Fatal("loose proof schema accepted")
		}
	}
}

func TestAssuranceNeedsAScanOfBothLinuxTargets(t *testing.T) {
	verify := func(edit func(*testing.T, *proofModel)) error {
		m := newProofModel(t)
		edit(t, m)
		m.b.Assurance = signProof(m.a, m.keys["assurance"])
		m.save(t)
		_, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, m.s.Build, m.at)
		return e
	}
	if e := verify(func(*testing.T, *proofModel) {}); e != nil {
		t.Fatal(e)
	}
	// The stored one-hour runs hold one scan without a target.
	if e := verify(func(t *testing.T, m *proofModel) {
		x := m.execution(t, 0)
		x.Target = ""
		m.a.GovulnExecution, m.a.GovulncheckARM64 = m.json(t, x), nil
	}); e != nil {
		t.Fatal("older assurance unreadable", e)
	}
	for name, edit := range map[string]func(*testing.T, *proofModel){
		"arm64 missing": func(_ *testing.T, m *proofModel) { m.a.GovulncheckARM64 = nil },
		"amd64 twice":   func(_ *testing.T, m *proofModel) { m.a.GovulncheckARM64.Execution = m.a.GovulnExecution },
		"host scan": func(t *testing.T, m *proofModel) {
			x := m.execution(t, 0)
			x.Target = ""
			m.a.GovulnExecution = m.json(t, x)
		},
	} {
		if verify(edit) == nil {
			t.Error("accepted", name)
		}
	}
	if len(govulnScans(AssuranceProof{}, govulnTargetsRequired)) != 0 || len(govulnScans(AssuranceProof{}, govulnTargetsRequired.Add(-time.Second))) != 1 {
		t.Error("the exception for older assurances has no end")
	}
}

func verifyGovulnJSON(b []byte, disclosed []string) error {
	modules, e := govulnModules(b)
	if e == nil && !disclosedExactly(modules, disclosed) {
		e = proofError()
	}
	return e
}

func TestAssuranceDisclosesAdvisoriesOfEitherTarget(t *testing.T) {
	for _, listed := range []bool{true, false} {
		m := newProofModel(t)
		// Only the arm64 scan has a module-only advisory.
		report := m.asset(t, []byte(testGovulnReport()+`{"finding":{"osv":"GO-2026-5932","trace":[{"module":"example.test/module"}]}}`+"\n"))
		x := m.execution(t, 0)
		x.Target, x.Stdout = LinuxARM64, report
		m.a.GovulncheckARM64 = &GovulnCapture{report, m.json(t, x)}
		if listed {
			m.a.ModuleAdvisories = []string{"GO-2026-5932"}
		}
		m.b.Assurance = signProof(m.a, m.keys["assurance"])
		m.save(t)
		if _, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, m.s.Build, m.at); (e == nil) != listed {
			t.Error(listed, e)
		}
	}
}
