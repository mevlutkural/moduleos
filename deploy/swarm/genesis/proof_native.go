package genesis

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/moby/moby/client"
)

func executableProof() (string, error) {
	p, e := os.Executable()
	if e != nil {
		return "", proofError()
	}
	f, e := os.Open(p)
	if e != nil {
		return "", proofError()
	}
	defer f.Close()
	return hashNativeFile(f)
}
func signProof(value any, k ed25519.PrivateKey) ProofEnvelope {
	p, _ := json.Marshal(value)
	pub := k.Public().(ed25519.PublicKey)
	return ProofEnvelope{PayloadType: proofPayloadType, Payload: base64.StdEncoding.EncodeToString(p), Signatures: []ProofSignature{{KeyID: hashLab(pub), Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(k, dssePAE(proofPayloadType, p)))}}}
}
func loadCandidateSubject(candidatePath, trustPath string) (CandidateProof, ProofTrust, error) {
	var subject CandidateProof
	var trust ProofTrust
	var env ProofEnvelope
	b, e := privateLabRead(trustPath, 16384)
	if e != nil || decodeLab(b, &trust) != nil || !validProofTrust(trust) {
		return subject, trust, proofError()
	}
	b, e = privateLabRead(candidatePath, 4<<20)
	k, _ := proofRole(trust, "candidate")
	if e != nil || decodeLab(b, &env) != nil || verifyProofEnvelope(env, k, &subject) != nil || subject.Source != trust.Source {
		return subject, trust, proofError()
	}
	root, e := os.OpenRoot(filepath.Dir(candidatePath))
	if e != nil {
		return subject, trust, proofError()
	}
	defer root.Close()
	if (&proofFiles{root: root, seen: map[string]int64{}}).candidate(subject) != nil {
		return subject, trust, proofError()
	}
	return subject, trust, nil
}

// CaptureNativeSmoke does real, read-only inspection/probes on the pinned native
// guest. It cannot accept caller-provided platform/pass/sample declarations.
// No pull, build, container start, signal, cleanup or host mutation occurs here.
func CaptureNativeSmoke(ctx context.Context, guardPath, candidatePath, trustPath, keyPath, apiBase string) (ProofEnvelope, error) {
	if ctx == nil || ctx.Err() != nil {
		return ProofEnvelope{}, proofError()
	}
	g, e := LoadLabGuard(guardPath)
	if e != nil || runtime.GOOS != "linux" || os.Geteuid() != 0 || string(g.Platform) != "linux/"+runtime.GOARCH || !g.NativeHost.valid() {
		return ProofEnvelope{}, proofError()
	}
	s, t, e := loadCandidateSubject(candidatePath, trustPath)
	if e != nil {
		return ProofEnvelope{}, e
	}
	k, e := proofRole(t, "native-"+string(g.Platform))
	if e != nil || k.Machine != g.NativeHost.Machine {
		return ProofEnvelope{}, proofError()
	}
	key, e := loadSigningKey(keyPath, k.Public)
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	self, e := executableProof()
	if e != nil || self != s.Tools["native-"+string(g.Platform)].Digest {
		return ProofEnvelope{}, proofError()
	}
	base, e := ObserverBase(apiBase)
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	u, _ := url.Parse(base)
	port, _ := strconv.ParseUint(u.Port(), 10, 32)
	cli, e := client.New(client.WithHost("unix:///var/run/docker.sock"), client.WithResponseHook(func(r *http.Response) {
		if r.Body != nil {
			r.Body = &labBody{ReadCloser: r.Body, remaining: 1 << 20}
		}
	}))
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	defer cli.Close()
	h := &labHost{g: g, cli: cli}
	if !h.dedicatedHost() {
		return ProofEnvelope{}, proofError()
	}
	bounded, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	o, reason := h.identity(bounded)
	if reason != "ok" {
		return ProofEnvelope{}, proofError()
	}
	info, e := cli.Info(bounded, client.InfoOptions{})
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	service, e := cli.ServiceInspect(bounded, g.ControlServiceID, client.ServiceInspectOptions{})
	if e != nil || service.Service.Spec.EndpointSpec == nil {
		return ProofEnvelope{}, proofError()
	}
	bound := false
	for _, p := range service.Service.Spec.EndpointSpec.Ports {
		bound = bound || (uint64(p.PublishedPort) == port && string(p.Protocol) == "tcp")
	}
	if !bound {
		return ProofEnvelope{}, proofError()
	}
	kernel, e := nativeKernelArch()
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	n := NativeSmokeProof{Schema: ProofVersion, Kind: "native-smoke", Source: s.Source, Index: s.Index.Digest, Platform: g.Platform, Manifest: imageDigest(g.CandidateReference), Config: g.CandidateConfig, Machine: g.NativeHost.Machine, Collector: self, RuntimeOS: runtime.GOOS, RuntimeArch: runtime.GOARCH, KernelArch: kernel, EngineArch: info.Info.Architecture, Observation: o, Samples: []NativeSmokeSample{}}
	start := time.Now()
	c, tr := loopbackClient(base, 3*time.Second)
	defer tr.CloseIdleConnections()
	for round := 0; round < 3; round++ {
		for _, probe := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
			r, e := http.NewRequestWithContext(bounded, "GET", base+"/api/v1/"+string(probe), nil)
			if e != nil {
				return ProofEnvelope{}, proofError()
			}
			r.Header.Set("Accept-Encoding", "identity")
			x, e := c.Do(r)
			if e != nil {
				return ProofEnvelope{}, proofError()
			}
			b, readErr := io.ReadAll(io.LimitReader(x.Body, 16385))
			x.Body.Close()
			if readErr != nil || len(b) > 16384 || nativeProbeStatus(probe, x.StatusCode, x.Header.Get("Content-Type"), x.Header.Get("Content-Encoding"), b, s.Build) != Healthy {
				return ProofEnvelope{}, proofError()
			}
			n.Samples = append(n.Samples, NativeSmokeSample{Probe: probe, HTTP: x.StatusCode, Build: s.Build, ElapsedNS: int64(time.Since(start))})
		}
		if round < 2 {
			timer := time.NewTimer(time.Second)
			select {
			case <-bounded.Done():
				timer.Stop()
				return ProofEnvelope{}, proofError()
			case <-timer.C:
			}
		}
	}
	after, reason := h.identity(bounded)
	if reason != "ok" || after.ControlProcess != o.ControlProcess || after.ControlImage != o.ControlImage || after.Boot != o.Boot {
		return ProofEnvelope{}, proofError()
	}
	env := signProof(n, key)
	if verifyNativeProof(env, k, s) != nil {
		return ProofEnvelope{}, proofError()
	}
	return env, nil
}

func nativeProbeStatus(probe ProbeID, code int, contentType, encoding string, body []byte, expected ExpectedBuild) ProbeStatus {
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return InvalidResponse
	}
	return validateProbe(probe, code, media, encoding, body, expected)
}

// A role-specific signing API for already collected raw assurance assets. The
// content readers execute before signing. Native observations cannot be signed
// through this path: they must come from CaptureNativeSmoke.
func SignCandidateProof(subjectPath, trustPath, keyPath string) (ProofEnvelope, error) {
	var s CandidateProof
	var t ProofTrust
	b, e := privateLabRead(trustPath, 16384)
	if e != nil || decodeLab(b, &t) != nil || !validProofTrust(t) {
		return ProofEnvelope{}, proofError()
	}
	b, e = privateLabRead(subjectPath, 4<<20)
	if e != nil || decodeLab(b, &s) != nil || s.Source != t.Source {
		return ProofEnvelope{}, proofError()
	}
	root, e := os.OpenRoot(filepath.Dir(subjectPath))
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	defer root.Close()
	if (&proofFiles{root: root, seen: map[string]int64{}}).candidate(s) != nil {
		return ProofEnvelope{}, proofError()
	}
	k, _ := proofRole(t, "candidate")
	key, e := loadSigningKey(keyPath, k.Public)
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	return signProof(s, key), nil
}
func SignAssuranceProof(assurancePath, candidatePath, trustPath, keyPath string, at time.Time) (ProofEnvelope, error) {
	s, t, e := loadCandidateSubject(candidatePath, trustPath)
	if e != nil {
		return ProofEnvelope{}, e
	}
	b, e := privateLabRead(assurancePath, 4<<20)
	var a AssuranceProof
	if e != nil || decodeLab(b, &a) != nil {
		return ProofEnvelope{}, proofError()
	}
	root, e := os.OpenRoot(filepath.Dir(assurancePath))
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	defer root.Close()
	if _, e := (&proofFiles{root: root, seen: map[string]int64{}}).assurance(a, s, t, at); e != nil {
		return ProofEnvelope{}, proofError()
	}
	k, _ := proofRole(t, "assurance")
	key, e := loadSigningKey(keyPath, k.Public)
	if e != nil {
		return ProofEnvelope{}, proofError()
	}
	return signProof(a, key), nil
}
