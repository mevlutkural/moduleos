package genesis

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const ProofVersion = "genesis-candidate-proof-v1"
const proofPayloadType = "application/vnd.moduleos.genesis-proof.v1+json"

// Trust is supplied independently, never taken from the signed bundle itself.
// Key IDs are only hints. Verification always uses the pinned role public key.
type ProofTrust struct {
	Schema  string     `json:"schema"`
	Source  string     `json:"source"`
	Builder string     `json:"builder"`
	Keys    []ProofKey `json:"keys"`
}
type ProofKey struct {
	Role    string `json:"role"`
	Public  string `json:"public"`
	Machine string `json:"machine,omitempty"`
}
type ProofSignature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}
type ProofEnvelope struct {
	PayloadType string           `json:"payloadType"`
	Payload     string           `json:"payload"`
	Signatures  []ProofSignature `json:"signatures"`
}
type ProofBundle struct {
	Schema    string          `json:"schema"`
	Candidate ProofEnvelope   `json:"candidate"`
	Native    []ProofEnvelope `json:"native"`
	Assurance ProofEnvelope   `json:"assurance"`
}
type ProofAsset struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}
type CandidatePlatform struct {
	Platform Platform   `json:"platform"`
	Manifest ProofAsset `json:"manifest"`
	Config   ProofAsset `json:"config"`
}
type CandidateProof struct {
	HarnessSource ProofAsset            `json:"harness_source"`
	Distribution  string                `json:"distribution"`
	SourceArchive ProofAsset            `json:"source_archive"`
	AgentPublic   string                `json:"agent_public"`
	WitnessPublic string                `json:"witness_public"`
	Schema        string                `json:"schema"`
	Kind          string                `json:"kind"`
	Source        string                `json:"source"`
	Build         ExpectedBuild         `json:"build"`
	Index         ProofAsset            `json:"index"`
	Platforms     []CandidatePlatform   `json:"platforms"`
	Tools         map[string]ProofAsset `json:"tools"`
	Assets        []ProofAsset          `json:"assets"`
}
type NativeSmokeProof struct {
	Schema      string              `json:"schema"`
	Kind        string              `json:"kind"`
	Source      string              `json:"source"`
	Index       string              `json:"index"`
	Platform    Platform            `json:"platform"`
	Manifest    string              `json:"manifest"`
	Config      string              `json:"config"`
	Machine     string              `json:"machine"`
	Collector   string              `json:"collector"`
	RuntimeOS   string              `json:"runtime_os"`
	RuntimeArch string              `json:"runtime_arch"`
	KernelArch  string              `json:"kernel_arch"`
	EngineArch  string              `json:"engine_arch"`
	Observation LabObservation      `json:"observation"`
	Samples     []NativeSmokeSample `json:"samples"`
}
type NativeSmokeSample struct {
	Probe     ProbeID       `json:"probe"`
	HTTP      int           `json:"http"`
	Build     ExpectedBuild `json:"build"`
	ElapsedNS int64         `json:"elapsed_ns"`
}
type ImageAssurance struct {
	Platform Platform   `json:"platform"`
	Scan     ProofAsset `json:"scan"`
	SBOM     ProofAsset `json:"sbom"`
}
type AssuranceProof struct {
	Schema           string           `json:"schema"`
	Kind             string           `json:"kind"`
	Source           string           `json:"source"`
	Index            string           `json:"index"`
	IssuedUTC        string           `json:"issued_utc"`
	CI               ProofAsset       `json:"ci"`
	Govulncheck      ProofAsset       `json:"govulncheck"`
	GovulnExecution  ProofAsset       `json:"govuln_execution"`
	GovulncheckARM64 *GovulnCapture   `json:"govulncheck_arm64,omitempty"` // the fields above are for linux/amd64
	Gitleaks         ProofAsset       `json:"gitleaks"`
	SourceSBOM       ProofAsset       `json:"source_sbom"`
	Notices          ProofAsset       `json:"notices"`
	Provenance       ProofAsset       `json:"provenance"`
	Images           []ImageAssurance `json:"images"`
	ModuleAdvisories []string         `json:"module_advisories"`
}
type VerifiedCandidate struct {
	Configuration  string
	Digest         string
	Subject        CandidateProof
	Agent, Witness string
	AssuranceUTC   time.Time
	govulnFinished time.Time
}

func (v *VerifiedCandidate) assuranceFreshAt(at time.Time) bool {
	return v != nil && proofTimeFresh(at, v.AssuranceUTC) && proofTimeFresh(at, v.govulnFinished)
}

func dssePAE(typ string, payload []byte) []byte {
	return []byte(fmt.Sprintf("DSSEv1 %d %s %d %s", len(typ), typ, len(payload), payload))
}
func proofError() error { return errors.New("candidate_proof_invalid") }
func verifyProofEnvelope(e ProofEnvelope, key ProofKey, out any) error {
	if e.PayloadType != proofPayloadType || len(e.Signatures) != 1 || len(e.Payload) > 12<<20 {
		return proofError()
	}
	p, err := base64.StdEncoding.DecodeString(e.Payload)
	if err != nil || len(p) > 8<<20 {
		return proofError()
	}
	pub, ok := publicKey(key.Public)
	sig, err := base64.StdEncoding.DecodeString(e.Signatures[0].Sig)
	if !ok || err != nil || e.Signatures[0].KeyID != hashLab(pub) || !ed25519.Verify(pub, dssePAE(e.PayloadType, p), sig) || decodeLab(p, out) != nil {
		return proofError()
	}
	return nil
}
func proofRole(t ProofTrust, role string) (ProofKey, error) {
	for _, k := range t.Keys {
		if k.Role == role {
			return k, nil
		}
	}
	return ProofKey{}, proofError()
}
func validProofTrust(t ProofTrust) bool {
	if t.Schema != ProofVersion || !revision.MatchString(t.Source) || !strings.HasPrefix(t.Builder, "https://") || len(t.Builder) > 256 || len(t.Keys) < 3 || len(t.Keys) > 4 {
		return false
	}
	roles, keys := map[string]bool{}, map[string]bool{}
	for _, k := range t.Keys {
		if k.Role != "candidate" && k.Role != "assurance" && k.Role != "native-linux/amd64" && k.Role != "native-linux/arm64" {
			return false
		}
		if _, ok := publicKey(k.Public); !ok || roles[k.Role] || keys[k.Public] {
			return false
		}
		roles[k.Role] = true
		keys[k.Public] = true
		if strings.HasPrefix(k.Role, "native-") {
			if !digest.MatchString(k.Machine) {
				return false
			}
		} else if k.Machine != "" {
			return false
		}
	}
	return roles["candidate"] && roles["assurance"]
}

type proofFiles struct {
	root  *os.Root
	bytes int64
	seen  map[string]int64
}

func (p *proofFiles) read(a ProofAsset, limit int64) ([]byte, error) {
	if !digest.MatchString(a.Digest) || a.Size <= 0 || a.Size > limit {
		return nil, proofError()
	}
	name := "sha256-" + strings.TrimPrefix(a.Digest, "sha256:")
	s, e := p.root.Lstat(name)
	if e != nil || !s.Mode().IsRegular() || s.Size() != a.Size {
		return nil, proofError()
	}
	f, e := openProofRoot(p.root, name)
	if e != nil {
		return nil, proofError()
	}
	defer f.Close()
	after, e := f.Stat()
	if e != nil || !os.SameFile(s, after) || !privateProofInfo(after) {
		return nil, proofError()
	}
	data, e := io.ReadAll(io.LimitReader(f, a.Size+1))
	last, e2 := f.Stat()
	if e != nil || e2 != nil || !privateProofInfo(last) || int64(len(data)) != a.Size || last.Size() != s.Size() || last.ModTime() != s.ModTime() || hashLab(data) != a.Digest {
		return nil, proofError()
	}
	if size, ok := p.seen[a.Digest]; ok {
		if size != a.Size {
			return nil, proofError()
		}
	} else {
		p.bytes += a.Size
		p.seen[a.Digest] = a.Size
	}
	if p.bytes > 1<<30 {
		return nil, proofError()
	}
	return data, nil
}
func (p *proofFiles) hash(a ProofAsset) error {
	if !digest.MatchString(a.Digest) || a.Size <= 0 || a.Size > 512<<20 {
		return proofError()
	}
	name := "sha256-" + strings.TrimPrefix(a.Digest, "sha256:")
	s, e := p.root.Lstat(name)
	if e != nil || !s.Mode().IsRegular() || s.Size() != a.Size {
		return proofError()
	}
	f, e := openProofRoot(p.root, name)
	if e != nil {
		return proofError()
	}
	defer f.Close()
	after, e := f.Stat()
	if e != nil || !os.SameFile(s, after) || !privateProofInfo(after) {
		return proofError()
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(f, a.Size+1))
	last, e2 := f.Stat()
	if e != nil || e2 != nil || !privateProofInfo(last) || n != a.Size || last.Size() != s.Size() || last.ModTime() != s.ModTime() || "sha256:"+hex.EncodeToString(h.Sum(nil)) != a.Digest {
		return proofError()
	}
	if size, ok := p.seen[a.Digest]; ok {
		if size != a.Size {
			return proofError()
		}
	} else {
		p.bytes += a.Size
		p.seen[a.Digest] = a.Size
	}
	if p.bytes > 1<<30 {
		return proofError()
	}
	return nil
}
func rawProofJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if uniqueValue(d, 0) != nil {
		return proofError()
	}
	if _, e := d.Token(); e != io.EOF {
		return proofError()
	}
	return json.Unmarshal(b, v)
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

// candidateTools are the frozen executables. The unsuffixed controller and
// witness run on the operator host; the amd64 pair runs on that target.
var candidateTools = []string{
	"controller", "witness", "controller-linux/amd64", "witness-linux/amd64",
	"agent-linux/amd64", "agent-linux/arm64", "native-linux/amd64", "native-linux/arm64",
}

func descriptorAsset(d ociDescriptor) ProofAsset { return ProofAsset{d.Digest, d.Size} }
func platformCandidate(s CandidateProof, p Platform) (CandidatePlatform, bool) {
	for _, x := range s.Platforms {
		if x.Platform == p {
			return x, true
		}
	}
	return CandidatePlatform{}, false
}
func (p *proofFiles) candidate(s CandidateProof) error {
	// This producer proves native OCI execution only. A separately shipped
	// binary requires its own native startup/provenance adapter; never let an
	// opaque extra-asset checksum silently certify such a distribution.
	if s.Distribution != "oci-images" || len(s.Assets) != 0 {
		return proofError()
	}
	if p.hash(s.SourceArchive) != nil {
		return proofError()
	}
	if p.hash(s.HarnessSource) != nil {
		return proofError()
	}
	if _, ok := publicKey(s.AgentPublic); !ok {
		return proofError()
	}
	if _, ok := publicKey(s.WitnessPublic); !ok || s.AgentPublic == s.WitnessPublic {
		return proofError()
	}
	if s.Schema != ProofVersion || s.Kind != "candidate" || !revision.MatchString(s.Source) || s.Build.Commit != s.Source || !buildVersion.MatchString(s.Build.Version) || s.Build.Version == "dev" || s.Build.Version == "unknown" || len(s.Platforms) != 2 || len(s.Tools) != len(candidateTools) || len(s.Assets) > 32 {
		return proofError()
	}
	if t, e := time.Parse(time.RFC3339Nano, s.Build.BuildDate); e != nil || t.IsZero() || !strings.HasSuffix(s.Build.BuildDate, "Z") {
		return proofError()
	}
	b, e := p.read(s.Index, 1<<20)
	if e != nil {
		return e
	}
	var index struct {
		Schema    int             `json:"schemaVersion"`
		Media     string          `json:"mediaType"`
		Manifests []ociDescriptor `json:"manifests"`
	}
	if rawProofJSON(b, &index) != nil || index.Schema != 2 || index.Media != "application/vnd.oci.image.index.v1+json" || len(index.Manifests) != 2 {
		return proofError()
	}
	seen := map[Platform]bool{}
	for _, d := range index.Manifests {
		platform := Platform(d.Platform.OS + "/" + d.Platform.Architecture)
		if (platform != LinuxAMD64 && platform != LinuxARM64) || seen[platform] {
			return proofError()
		}
		seen[platform] = true
		x, ok := platformCandidate(s, platform)
		if !ok || x.Manifest != descriptorAsset(d) || d.MediaType != "application/vnd.oci.image.manifest.v1+json" {
			return proofError()
		}
		b, e = p.read(x.Manifest, 1<<20)
		if e != nil {
			return e
		}
		var m struct {
			Schema int             `json:"schemaVersion"`
			Config ociDescriptor   `json:"config"`
			Layers []ociDescriptor `json:"layers"`
		}
		if rawProofJSON(b, &m) != nil || m.Schema != 2 || descriptorAsset(m.Config) != x.Config || len(m.Layers) == 0 || len(m.Layers) > 32 {
			return proofError()
		}
		b, e = p.read(x.Config, 1<<20)
		if e != nil {
			return e
		}
		var config struct {
			OS     string `json:"os"`
			Arch   string `json:"architecture"`
			Config struct {
				Labels map[string]string `json:"Labels"`
			} `json:"config"`
		}
		if rawProofJSON(b, &config) != nil || config.OS != "linux" || config.Arch != d.Platform.Architecture || config.Config.Labels["org.opencontainers.image.revision"] != s.Source {
			return proofError()
		}
		for _, layer := range m.Layers {
			if p.hash(descriptorAsset(layer)) != nil {
				return proofError()
			}
		}
	}
	for _, role := range candidateTools {
		a, ok := s.Tools[role]
		if !ok || p.hash(a) != nil {
			return proofError()
		}
	}
	for _, a := range s.Assets {
		if p.hash(a) != nil {
			return proofError()
		}
	}
	return nil
}

func verifyNativeProof(e ProofEnvelope, k ProofKey, s CandidateProof) error {
	var n NativeSmokeProof
	if verifyProofEnvelope(e, k, &n) != nil {
		return proofError()
	}
	x, ok := platformCandidate(s, n.Platform)
	arch := strings.TrimPrefix(string(n.Platform), "linux/")
	archOK := func(v string) bool {
		return v == arch || (arch == "amd64" && v == "x86_64") || (arch == "arm64" && v == "aarch64")
	}
	o := n.Observation
	if !ok || n.Schema != ProofVersion || n.Kind != "native-smoke" || k.Role != "native-"+string(n.Platform) || n.Source != s.Source || n.Index != s.Index.Digest || n.Manifest != x.Manifest.Digest || n.Config != x.Config.Digest || n.Machine != k.Machine || n.Collector != s.Tools["native-"+string(n.Platform)].Digest || n.RuntimeOS != "linux" || n.RuntimeArch != arch || !archOK(n.KernelArch) || !archOK(n.EngineArch) || o.Platform != n.Platform || o.Source != s.Source || o.CandidateManifest != n.Manifest || o.ControlImage != n.Config || !digest.MatchString(o.ControlProcess) || !digest.MatchString(o.Boot) || !digest.MatchString(o.Configuration) || len(n.Samples) != 9 {
		return proofError()
	}
	for i, r := range n.Samples {
		if r.Probe != []ProbeID{LiveProbe, ReadyProbe, VersionProbe}[i%3] || r.HTTP != 200 || r.ElapsedNS < 0 || (i > 0 && r.ElapsedNS < n.Samples[i-1].ElapsedNS) || r.Build != s.Build {
			return proofError()
		}
	}
	if n.Samples[8].ElapsedNS < int64(2*time.Second) || n.Samples[8].ElapsedNS > int64(45*time.Second) {
		return proofError()
	}
	return nil
}

func VerifyCandidateBundle(path, trustPath string, g LabGuard, build ExpectedBuild, at time.Time) (VerifiedCandidate, error) {
	var result VerifiedCandidate
	if !labNoSymlinkDirectory(filepath.Dir(path), true) {
		return result, proofError()
	}
	b, e := privateLabRead(trustPath, 16384)
	var trust ProofTrust
	if e != nil || decodeLab(b, &trust) != nil || !validProofTrust(trust) || trust.Source != g.Source {
		return result, proofError()
	}
	b, e = privateLabRead(path, 16<<20)
	var bundle ProofBundle
	if e != nil || decodeLab(b, &bundle) != nil || bundle.Schema != ProofVersion || len(bundle.Native) < 1 || len(bundle.Native) > 2 {
		return result, proofError()
	}
	result.Digest = hashLab(b)
	root, e := os.OpenRoot(filepath.Dir(path))
	if e != nil {
		return result, proofError()
	}
	defer root.Close()
	files := &proofFiles{root: root, seen: map[string]int64{}}
	k, _ := proofRole(trust, "candidate")
	if verifyProofEnvelope(bundle.Candidate, k, &result.Subject) != nil || files.candidate(result.Subject) != nil {
		return VerifiedCandidate{}, proofError()
	}
	s := result.Subject
	for _, key := range trust.Keys {
		if key.Public == s.AgentPublic || key.Public == s.WitnessPublic {
			return VerifiedCandidate{}, proofError()
		}
	}
	if g.Faults == nil || s.AgentPublic != g.Faults.AgentPublic || s.WitnessPublic != g.Faults.WitnessPublic {
		return VerifiedCandidate{}, proofError()
	}
	target, ok := platformCandidate(s, g.Platform)
	if !ok || s.Source != g.Source || s.Build != build || target.Manifest.Digest != imageDigest(g.CandidateReference) || target.Config.Digest != g.CandidateConfig {
		return VerifiedCandidate{}, proofError()
	}
	// The architectures run independently, possibly before the other host
	// exists. Each bundle must prove native execution for its own target; any
	// second native proof is verified too, never ignored.
	nativeSeen := map[Platform]bool{}
	for _, env := range bundle.Native {
		valid := false
		for _, platform := range []Platform{LinuxAMD64, LinuxARM64} {
			key, _ := proofRole(trust, "native-"+string(platform))
			if verifyNativeProof(env, key, s) == nil && !nativeSeen[platform] {
				if platform == g.Platform {
					var n NativeSmokeProof
					if verifyProofEnvelope(env, key, &n) != nil || n.Machine != g.NativeHost.Machine {
						return VerifiedCandidate{}, proofError()
					}
					result.Configuration = n.Observation.Configuration
				}
				nativeSeen[platform] = true
				valid = true
				break
			}
		}
		if !valid {
			return VerifiedCandidate{}, proofError()
		}
	}
	if !nativeSeen[g.Platform] {
		return VerifiedCandidate{}, proofError()
	}
	key, _ := proofRole(trust, "assurance")
	var assurance AssuranceProof
	if verifyProofEnvelope(bundle.Assurance, key, &assurance) != nil {
		return VerifiedCandidate{}, proofError()
	}
	result.govulnFinished, e = files.assurance(assurance, s, trust, at)
	if e != nil {
		return VerifiedCandidate{}, proofError()
	}
	result.AssuranceUTC, _ = time.Parse(time.RFC3339Nano, assurance.IssuedUTC)
	result.Agent = s.Tools["agent-"+string(g.Platform)].Digest
	result.Witness = s.Tools[toolRole("witness", g)].Digest
	return result, nil
}
