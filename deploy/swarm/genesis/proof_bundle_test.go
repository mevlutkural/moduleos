package genesis

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Synthetic signed bytes exercise parsing and binding, never native execution
// or an assertion that a real scanner/candidate/campaign has passed.
type proofModel struct {
	dir, path, trustPath string
	g                    LabGuard
	t                    ProofTrust
	s                    CandidateProof
	a                    AssuranceProof
	b                    ProofBundle
	keys                 map[string]ed25519.PrivateKey
	at                   time.Time
}

func (m *proofModel) asset(t *testing.T, b []byte) ProofAsset {
	t.Helper()
	a := ProofAsset{hashLab(b), int64(len(b))}
	if e := os.WriteFile(filepath.Join(m.dir, "sha256-"+strings.TrimPrefix(a.Digest, "sha256:")), b, 0600); e != nil {
		t.Fatal(e)
	}
	return a
}
func (m *proofModel) json(t *testing.T, v any) ProofAsset {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return m.asset(t, b)
}
func (m *proofModel) save(t *testing.T) {
	t.Helper()
	b, _ := json.Marshal(m.b)
	if e := os.WriteFile(m.path, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func newProofModel(t *testing.T) *proofModel { return newProofModelFor(t, func(*LabGuard) {}) }
func newProofModelFor(t *testing.T, change func(*LabGuard)) *proofModel {
	t.Helper()
	g, _, _ := nativeTestGuard(t)
	change(&g)
	dir, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	os.Chmod(dir, 0700)
	m := &proofModel{dir: dir, g: g, path: filepath.Join(dir, "bundle.json"), trustPath: filepath.Join(dir, "trust.json"), keys: map[string]ed25519.PrivateKey{}, at: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}
	m.t = ProofTrust{Schema: ProofVersion, Source: g.Source, Builder: "https://github.com/mevlutkural/moduleos/.github/workflows/release.yml"}
	for _, role := range []string{"candidate", "assurance", "native-linux/amd64", "native-linux/arm64"} {
		pub, key, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			t.Fatal(e)
		}
		k := ProofKey{Role: role, Public: base64.StdEncoding.EncodeToString(pub)}
		if strings.HasPrefix(role, "native-") {
			k.Machine = testDigest(role)
			if role == "native-"+string(g.Platform) {
				k.Machine = g.NativeHost.Machine
			}
		}
		m.t.Keys = append(m.t.Keys, k)
		m.keys[role] = key
	}
	m.s = CandidateProof{Schema: ProofVersion, Kind: "candidate", Source: g.Source, Build: ExpectedBuild{Version: "v0.1.0-rc.1", Commit: g.Source, BuildDate: m.at.Add(-time.Hour).Format(time.RFC3339Nano)}, Tools: map[string]ProofAsset{}, Assets: []ProofAsset{}, AgentPublic: g.Faults.AgentPublic, WitnessPublic: g.Faults.WitnessPublic}
	m.s.SourceArchive = m.asset(t, proofTar(t, map[string]string{"go.mod": "module github.com/mevlutkural/moduleos\n"}))
	m.s.HarnessSource = m.asset(t, proofTar(t, map[string]string{"deploy/swarm/genesis/model.go": "package genesis\n"}))
	m.s.Distribution = "oci-images"
	for _, role := range candidateTools {
		m.s.Tools[role] = m.asset(t, []byte("synthetic binary "+role))
	}
	manifests := []any{}
	for _, p := range []Platform{LinuxAMD64, LinuxARM64} {
		arch := strings.TrimPrefix(string(p), "linux/")
		c := m.json(t, map[string]any{"os": "linux", "architecture": arch, "config": map[string]any{"Labels": map[string]string{"org.opencontainers.image.revision": g.Source}}})
		l := m.asset(t, []byte("synthetic layer "+arch))
		manifest := m.json(t, map[string]any{"schemaVersion": 2, "config": map[string]any{"digest": c.Digest, "size": c.Size}, "layers": []any{map[string]any{"digest": l.Digest, "size": l.Size}}})
		m.s.Platforms = append(m.s.Platforms, CandidatePlatform{p, manifest, c})
		manifests = append(manifests, map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": manifest.Digest, "size": manifest.Size, "platform": map[string]string{"os": "linux", "architecture": arch}})
	}
	m.s.Index = m.json(t, map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": manifests})
	x, _ := platformCandidate(m.s, g.Platform)
	m.g.CandidateReference = "fixture/candidate@" + x.Manifest.Digest
	m.g.CandidateConfig = x.Config.Digest
	m.b = ProofBundle{Schema: ProofVersion, Candidate: signProof(m.s, m.keys["candidate"])}
	for _, p := range []Platform{LinuxAMD64, LinuxARM64} {
		x, _ := platformCandidate(m.s, p)
		k, _ := proofRole(m.t, "native-"+string(p))
		o := testLabObservation(m.g)
		o.Platform = p
		o.CandidateManifest = x.Manifest.Digest
		o.ControlImage = x.Config.Digest
		n := NativeSmokeProof{Schema: ProofVersion, Kind: "native-smoke", Source: g.Source, Index: m.s.Index.Digest, Platform: p, Manifest: x.Manifest.Digest, Config: x.Config.Digest, Machine: k.Machine, Collector: m.s.Tools["native-"+string(p)].Digest, RuntimeOS: "linux", RuntimeArch: strings.TrimPrefix(string(p), "linux/"), KernelArch: strings.TrimPrefix(string(p), "linux/"), EngineArch: strings.TrimPrefix(string(p), "linux/"), Observation: o}
		for i := 0; i < 9; i++ {
			n.Samples = append(n.Samples, NativeSmokeSample{Probe: []ProbeID{LiveProbe, ReadyProbe, VersionProbe}[i%3], HTTP: 200, Build: m.s.Build, ElapsedNS: int64(i) * int64(time.Second)})
		}
		m.b.Native = append(m.b.Native, signProof(n, m.keys["native-"+string(p)]))
	}
	sbom := func(subject string) ProofAsset {
		return m.json(t, map[string]any{"spdxVersion": "SPDX-2.3", "SPDXID": "SPDXRef-DOCUMENT", "dataLicense": "CC0-1.0", "documentNamespace": "https://example.test/synthetic", "documentDescribes": []string{"SPDXRef-package"}, "creationInfo": map[string]any{"creators": []string{"Tool: synthetic-test"}}, "packages": []any{map[string]any{"SPDXID": "SPDXRef-package", "name": "synthetic-package", "versionInfo": "1", "licenseDeclared": "MIT", "checksums": []any{map[string]string{"algorithm": "SHA256", "checksumValue": strings.TrimPrefix(subject, "sha256:")}}}}})
	}
	ci := m.json(t, map[string]any{"head_sha": g.Source, "conclusion": "success", "status": "completed", "id": 1, "path": ".github/workflows/ci.yml", "repository": map[string]string{"full_name": "mevlutkural/moduleos"}})
	gov := m.asset(t, []byte(testGovulnReport()))
	subjects := []any{map[string]any{"name": "candidate", "digest": map[string]string{"sha256": strings.TrimPrefix(m.s.Index.Digest, "sha256:")}}}
	subjects = append(subjects, map[string]any{"name": "source", "digest": map[string]string{"sha256": strings.TrimPrefix(m.s.SourceArchive.Digest, "sha256:")}})
	subjects = append(subjects, map[string]any{"name": "harness", "digest": map[string]string{"sha256": strings.TrimPrefix(m.s.HarnessSource.Digest, "sha256:")}})
	for role, tool := range m.s.Tools {
		subjects = append(subjects, map[string]any{"name": role, "digest": map[string]string{"sha256": strings.TrimPrefix(tool.Digest, "sha256:")}})
	}
	for _, p := range m.s.Platforms {
		subjects = append(subjects, map[string]any{"name": string(p.Platform), "digest": map[string]string{"sha256": strings.TrimPrefix(p.Manifest.Digest, "sha256:")}})
	}
	provenance := m.json(t, map[string]any{"_type": "https://in-toto.io/Statement/v1", "predicateType": "https://slsa.dev/provenance/v1", "subject": subjects, "predicate": map[string]any{"buildDefinition": map[string]any{"buildType": "https://example.test/synthetic", "resolvedDependencies": []any{map[string]any{"uri": "git+https://github.com/mevlutkural/moduleos", "digest": map[string]string{"gitCommit": g.Source}}}}, "runDetails": map[string]any{"builder": map[string]string{"id": m.t.Builder}, "metadata": map[string]string{"invocationId": "synthetic-only", "startedOn": m.at.Add(-time.Hour).Format(time.RFC3339Nano), "finishedOn": m.at.Add(-time.Minute).Format(time.RFC3339Nano)}}}})
	m.a = AssuranceProof{Schema: ProofVersion, Kind: "assurance", Source: g.Source, Index: m.s.Index.Digest, IssuedUTC: m.at.Format(time.RFC3339Nano), CI: ci, Govulncheck: gov, Gitleaks: m.asset(t, []byte("[]")), SourceSBOM: sbom(m.s.SourceArchive.Digest), Notices: m.asset(t, []byte("synthetic-package MIT")), Provenance: provenance, ModuleAdvisories: []string{}}
	execution := m.execution(t, 0)
	m.a.GovulnExecution = m.json(t, execution)
	execution.Target = LinuxARM64
	m.a.GovulncheckARM64 = &GovulnCapture{gov, m.json(t, execution)}
	for _, p := range m.s.Platforms {
		scan := m.json(t, map[string]any{"SchemaVersion": 2, "ArtifactName": "candidate@" + p.Manifest.Digest, "ArtifactType": "container_image", "Metadata": map[string]any{"ImageID": p.Config.Digest}, "Results": []any{map[string]any{"Target": "synthetic", "Class": "os-pkgs", "Type": "alpine", "Vulnerabilities": []any{}}}})
		m.a.Images = append(m.a.Images, ImageAssurance{p.Platform, scan, sbom(p.Manifest.Digest)})
	}
	m.b.Assurance = signProof(m.a, m.keys["assurance"])
	data, _ := json.Marshal(m.t)
	os.WriteFile(m.trustPath, data, 0600)
	m.save(t)
	return m
}
func TestCandidateBundleExactBindingsAndNoQualificationClaim(t *testing.T) {
	m := newProofModel(t)
	v, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, m.s.Build, m.at)
	if e != nil || v.Digest == "" || v.Agent != m.s.Tools["agent-linux/arm64"].Digest {
		t.Fatalf("synthetic contract: %v", e)
	}
	g := m.g
	g.Platform = LinuxAMD64
	x, _ := platformCandidate(m.s, g.Platform)
	g.CandidateReference = "candidate@" + x.Manifest.Digest
	g.CandidateConfig = x.Config.Digest
	if _, e = VerifyCandidateBundle(m.path, m.trustPath, g, m.s.Build, m.at); e == nil {
		t.Fatal("native proof of another machine accepted")
	}
	host := *g.NativeHost
	host.Machine = testDigest("native-" + string(g.Platform))
	g.NativeHost = &host
	if _, e = VerifyCandidateBundle(m.path, m.trustPath, g, m.s.Build, m.at); e != nil {
		t.Fatal(e)
	}
}
func TestCandidateBundleRejectsSignedButWrongOrIncompleteEvidence(t *testing.T) {
	for _, name := range []string{"unsigned", "wrong-trust", "duplicate-native", "missing-native", "wrong-build", "wrong-platform", "stale-assurance", "native-emulation", "native-identity", "native-sample", "tampered-blob", "bad-checksum", "missing-blob", "wrong-agent"} {
		t.Run(name, func(t *testing.T) {
			m := newProofModel(t)
			build := m.s.Build
			switch name {
			case "unsigned":
				m.b.Candidate.Signatures = nil
			case "wrong-trust":
				m.b.Candidate = signProof(m.s, m.keys["assurance"])
			case "duplicate-native":
				m.b.Native[1] = m.b.Native[0]
			case "missing-native":
				m.b.Native = m.b.Native[:1]
			case "wrong-build":
				build.Version = "v0.1.0-rc.2"
			case "wrong-platform":
				m.g.CandidateConfig = testDigest("wrong")
			case "stale-assurance":
				m.a.IssuedUTC = m.at.Add(-25 * time.Hour).Format(time.RFC3339Nano)
				m.b.Assurance = signProof(m.a, m.keys["assurance"])
			case "native-emulation", "native-identity", "native-sample":
				k, _ := proofRole(m.t, "native-linux/amd64")
				var n NativeSmokeProof
				verifyProofEnvelope(m.b.Native[0], k, &n)
				if name == "native-emulation" {
					n.KernelArch = "aarch64"
				}
				if name == "native-identity" {
					n.Observation.ControlImage = testDigest("wrong")
				}
				if name == "native-sample" {
					n.Samples[1].HTTP = 503
				}
				m.b.Native[0] = signProof(n, m.keys[k.Role])
			case "tampered-blob":
				os.WriteFile(filepath.Join(m.dir, "sha256-"+strings.TrimPrefix(m.s.Index.Digest, "sha256:")), []byte("tamper"), 0600)
			case "bad-checksum":
				m.s.Index.Digest = testDigest("wrong")
				m.b.Candidate = signProof(m.s, m.keys["candidate"])
			case "missing-blob":
				os.Remove(filepath.Join(m.dir, "sha256-"+strings.TrimPrefix(m.s.Platforms[0].Config.Digest, "sha256:")))
			case "wrong-agent":
				m.g.Faults.AgentPublic = m.g.Faults.WitnessPublic
			}
			m.save(t)
			if _, e := VerifyCandidateBundle(m.path, m.trustPath, m.g, build, m.at); e == nil {
				t.Fatal("invalid preparation accepted")
			}
		})
	}
}
func TestProofStageRegularStablePrivateAndNoOverwrite(t *testing.T) {
	dir, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	os.Chmod(dir, 0700)
	src := filepath.Join(dir, "source")
	os.WriteFile(src, []byte("proof bytes"), 0600)
	a, e := StageProofAsset(src, dir)
	if e != nil {
		t.Fatal(e)
	}
	b, e := StageProofAsset(src, dir)
	if e != nil || a != b {
		t.Fatal("idempotent verified staging")
	}
	link := filepath.Join(dir, "link")
	os.Symlink(src, link)
	if _, e = StageProofAsset(link, dir); e == nil {
		t.Fatal("link accepted")
	}
	os.WriteFile(filepath.Join(dir, "sha256-"+strings.TrimPrefix(a.Digest, "sha256:")), []byte("wrong"), 0600)
	if _, e = StageProofAsset(src, dir); e == nil {
		t.Fatal("overwrote corrupt blob")
	}
	if _, e = StageProofAsset(dir, dir); e == nil {
		t.Fatal("directory accepted")
	}
}
func TestNativeSmokeCannotAcceptDeclarationsOrUnsupportedHost(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if _, e := CaptureNativeSmoke(ctx, "missing", "missing", "missing", "missing", "http://127.0.0.1:1"); e == nil {
		t.Fatal("missing actual evidence accepted")
	}
}
