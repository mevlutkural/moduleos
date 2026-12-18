package genesis

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GenerateProofKey returns only the public key. The private seed/key never
// enters stdout, argv, an environment value or an evidence record.
func GenerateProofKey(path string) (string, error) {
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return "", proofError()
	}
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", proofError()
	}
	if f.Chmod(0600) != nil {
		f.Close()
		return "", proofError()
	}
	bytes := []byte(base64.StdEncoding.EncodeToString(key) + "\n")
	n, writeErr := f.Write(bytes)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil || n != len(bytes) {
		return "", proofError()
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// StageProofAsset creates a content-addressed private copy. The input must be a
// stable regular file; links and replacement races are refused. It does not
// certify where the bytes came from or execute any scanner/build operation.
func StageProofAsset(source, directory string) (ProofAsset, error) {
	var result ProofAsset
	if !labNoSymlinkDirectory(directory, true) {
		return result, proofError()
	}
	s, e := os.Lstat(source)
	if e != nil || !s.Mode().IsRegular() || s.Size() <= 0 || s.Size() > 512<<20 {
		return result, proofError()
	}
	f, e := openProofFile(source)
	if e != nil {
		return result, proofError()
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !os.SameFile(s, info) {
		return result, proofError()
	}
	h, e := hashNativeFile(f)
	if e != nil {
		return result, proofError()
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		return result, proofError()
	}
	root, e := os.OpenRoot(directory)
	if e != nil {
		return result, proofError()
	}
	defer root.Close()
	name := "sha256-" + strings.TrimPrefix(h, "sha256:")
	out, e := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil { // Existing content is never overwritten; verify it instead.
		p := &proofFiles{root: root, seen: map[string]int64{}}
		a := ProofAsset{h, s.Size()}
		if p.hash(a) != nil {
			return result, proofError()
		}
		return a, nil
	}
	if out.Chmod(0600) != nil {
		out.Close()
		return result, proofError()
	}
	n, copyErr := io.Copy(out, io.LimitReader(f, s.Size()+1))
	syncErr := out.Sync()
	closeErr := out.Close()
	after, statErr := f.Stat()
	if copyErr != nil || syncErr != nil || closeErr != nil || statErr != nil || n != s.Size() || after.Size() != s.Size() || after.ModTime() != s.ModTime() {
		return result, proofError()
	}
	result = ProofAsset{h, s.Size()}
	if (&proofFiles{root: root, seen: map[string]int64{}}).hash(result) != nil {
		return ProofAsset{}, proofError()
	}
	return result, nil
}

// AssembleCandidateBundle verifies every envelope, asset and observation again
// using independent trust. An existing destination is never replaced. A valid
// bundle is candidate preparation evidence, NOT a campaign or release pass.
func AssembleCandidateBundle(candidate, amd64, arm64, assurance, trustPath, guardPath, output string, at time.Time) (string, error) {
	var b ProofBundle
	b.Schema = ProofVersion
	files := []string{candidate, amd64, arm64, assurance}
	envs := []*ProofEnvelope{&b.Candidate, new(ProofEnvelope), new(ProofEnvelope), &b.Assurance}
	for i, path := range files {
		if path == "" && (i == 1 || i == 2) {
			continue // the other architecture's own run proves it
		}
		data, e := privateLabRead(path, 8<<20)
		if e != nil || decodeLab(data, envs[i]) != nil {
			return "", proofError()
		}
		if filepath.Clean(filepath.Dir(path)) != filepath.Clean(filepath.Dir(output)) {
			return "", proofError()
		}
	}
	for i := 1; i <= 2; i++ {
		if files[i] != "" {
			b.Native = append(b.Native, *envs[i])
		}
	}
	g, e := LoadLabGuard(guardPath)
	if e != nil {
		return "", proofError()
	}
	var subject CandidateProof
	t, e := loadProofTrust(trustPath)
	if e != nil {
		return "", proofError()
	}
	k, _ := proofRole(t, "candidate")
	if verifyProofEnvelope(b.Candidate, k, &subject) != nil {
		return "", proofError()
	}
	data, e := json.Marshal(b)
	if e != nil {
		return "", proofError()
	}
	// Write once; an invalid bundle is retained as invalid preparation evidence,
	// never renamed over an already verified candidate.
	f, e := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", proofError()
	}
	if f.Chmod(0600) != nil {
		f.Close()
		return "", proofError()
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return "", proofError()
	}
	v, e := VerifyCandidateBundle(output, trustPath, g, subject.Build, at)
	if e != nil {
		return "", e
	}
	return v.Digest, nil
}

func loadProofTrust(path string) (ProofTrust, error) {
	var t ProofTrust
	b, e := privateLabRead(path, 16384)
	if e != nil || decodeLab(b, &t) != nil || !validProofTrust(t) {
		return t, proofError()
	}
	return t, nil
}

func WriteProofEnvelope(path string, e ProofEnvelope) error {
	b, err := json.Marshal(e)
	if err != nil {
		return proofError()
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return proofError()
	}
	if f.Chmod(0600) != nil {
		f.Close()
		return proofError()
	}
	n, writeErr := f.Write(append(b, '\n'))
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil || n != len(b)+1 {
		return proofError()
	}
	return nil
}
