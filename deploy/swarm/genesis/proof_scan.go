package genesis

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The receipt is made only after the actual bounded scanner exits zero. Raw
// govulncheck JSONL has no EOF/completion record: a truncated prefix cannot
// itself establish successful completion. The pinned assurance signer remains
// responsible for authentic collection, just as for the other raw reports.
type GovulnExecution struct {
	Schema        string     `json:"schema"`
	Source        string     `json:"source"`
	Tool          string     `json:"tool"`
	Version       string     `json:"version"`
	Executable    string     `json:"executable"`
	Arguments     []string   `json:"arguments"`
	Target        Platform   `json:"target,omitempty"`
	StartedUTC    string     `json:"started_utc"`
	FinishedUTC   string     `json:"finished_utc"`
	ExitCode      *int       `json:"exit_code"`
	Stdout        ProofAsset `json:"stdout"`
	SourceArchive ProofAsset `json:"source_archive"`
	HarnessSource ProofAsset `json:"harness_source"`
	Tree          string     `json:"tree"`
}
type GovulnCapture struct {
	Report    ProofAsset `json:"govulncheck"`
	Execution ProofAsset `json:"govuln_execution"`
}

func validGovulnExecution(v GovulnExecution, subject CandidateProof, report ProofAsset, tree string, issued, at time.Time) bool {
	a, e := time.Parse(time.RFC3339Nano, v.StartedUTC)
	b, e2 := time.Parse(time.RFC3339Nano, v.FinishedUTC)
	return e == nil && e2 == nil && !b.Before(a) && b.Sub(a) <= 8*time.Minute && !b.After(issued) && proofTimeFresh(at, b) && issued.Sub(b) <= 24*time.Hour && v.Schema == ProofVersion && v.Source == subject.Source && v.SourceArchive == subject.SourceArchive && v.HarnessSource == subject.HarnessSource && v.Tree == tree && digest.MatchString(tree) && revision.MatchString(v.Source) && v.Tool == "govulncheck" && v.Version == "v1.1.4" && digest.MatchString(v.Executable) && sameJSON(v.Arguments, []string{"-json", "./..."}) && v.ExitCode != nil && *v.ExitCode == 0 && v.Stdout == report
}

// Assurances before this time hold one scan for the platform of its collector.
// The two passing one-hour runs reference such an assurance, so it stays
// readable. Both Linux targets of that source were scanned separately.
var govulnTargetsRequired = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

// govulnScans lists the scans that an assurance must hold: one for each target.
func govulnScans(a AssuranceProof, issued time.Time) map[Platform]GovulnCapture {
	main := GovulnCapture{a.Govulncheck, a.GovulnExecution}
	if a.GovulncheckARM64 == nil && issued.Before(govulnTargetsRequired) {
		return map[Platform]GovulnCapture{"": main}
	}
	if a.GovulncheckARM64 == nil {
		return nil
	}
	return map[Platform]GovulnCapture{LinuxAMD64: main, LinuxARM64: *a.GovulncheckARM64}
}

type proofOutput struct {
	data  bytes.Buffer
	limit int
}

func (b *proofOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.data.Len() {
		return 0, io.ErrShortWrite
	}
	return b.data.Write(p)
}
func writeProofAsset(directory string, data []byte) (ProofAsset, error) {
	if !labNoSymlinkDirectory(directory, true) || len(data) == 0 || len(data) > 8<<20 {
		return ProofAsset{}, proofError()
	}
	a := ProofAsset{hashLab(data), int64(len(data))}
	root, e := os.OpenRoot(directory)
	if e != nil {
		return ProofAsset{}, proofError()
	}
	defer root.Close()
	name := "sha256-" + strings.TrimPrefix(a.Digest, "sha256:")
	f, e := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		if (&proofFiles{root: root, seen: map[string]int64{}}).hash(a) != nil {
			return ProofAsset{}, proofError()
		}
		return a, nil
	}
	if f.Chmod(0600) != nil {
		f.Close()
		return ProofAsset{}, proofError()
	}
	n, e := f.Write(data)
	se := f.Sync()
	ce := f.Close()
	if e != nil || se != nil || ce != nil || n != len(data) {
		return ProofAsset{}, proofError()
	}
	return a, nil
}

// CaptureGovulncheck is a local, read-only scan, never a shell hook. No raw
// scanner output/stderr, host path or environment value is returned to the CLI.
// It scans only the verified candidate/harness archives in a private snapshot.
func CaptureGovulncheck(ctx context.Context, candidate, trust, scanner, directory string, target Platform) (GovulnCapture, error) {
	if ctx == nil || ctx.Err() != nil {
		return GovulnCapture{}, proofError()
	}
	s, _, e := loadCandidateSubject(candidate, trust)
	if e != nil {
		return GovulnCapture{}, e
	}
	return captureGovulncheck(ctx, s, filepath.Dir(candidate), scanner, directory, target)
}

// CaptureGovulncheckFromSubject collects the same receipt before signing. The
// receipt is evidence of collection and only gains authority when an assurance
// signature binds it to a verified, signed candidate.
func CaptureGovulncheckFromSubject(ctx context.Context, subject, scanner, directory string, target Platform) (GovulnCapture, error) {
	if ctx == nil || ctx.Err() != nil {
		return GovulnCapture{}, proofError()
	}
	var s CandidateProof
	b, e := privateLabRead(subject, 4<<20)
	if e != nil || decodeLab(b, &s) != nil {
		return GovulnCapture{}, proofError()
	}
	store := filepath.Dir(subject)
	if !labNoSymlinkDirectory(store, true) {
		return GovulnCapture{}, proofError()
	}
	root, e := os.OpenRoot(store)
	if e != nil {
		return GovulnCapture{}, proofError()
	}
	defer root.Close()
	if (&proofFiles{root: root, seen: map[string]int64{}}).candidate(s) != nil {
		return GovulnCapture{}, proofError()
	}
	return captureGovulncheck(ctx, s, store, scanner, directory, target)
}

func captureGovulncheck(ctx context.Context, s CandidateProof, store, scanner, directory string, target Platform) (result GovulnCapture, failure error) {
	if ctx == nil || ctx.Err() != nil || (target != LinuxAMD64 && target != LinuxARM64) || !filepath.IsAbs(scanner) || !labNoSymlinkDirectory(directory, true) {
		return GovulnCapture{}, proofError()
	}
	bounded, stop := context.WithTimeout(ctx, 8*time.Minute)
	defer stop()
	root, e := os.OpenRoot(store)
	if e != nil {
		return result, proofError()
	}
	defer root.Close()
	files, tree, e := (&proofFiles{root: root, seen: map[string]int64{}}).scanSnapshot(s)
	if e != nil {
		return result, e
	}
	f, e := openProofFile(scanner)
	if e != nil {
		return result, proofError()
	}
	defer f.Close()
	stat, e := f.Stat()
	if e != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > 512<<20 {
		return result, proofError()
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		return result, proofError()
	}
	h, e := hashNativeFile(f)
	if e != nil {
		return GovulnCapture{}, proofError()
	}
	private, e := os.MkdirTemp(directory, "scan-")
	if e != nil {
		return result, proofError()
	}
	defer func() {
		if os.RemoveAll(private) != nil {
			result = GovulnCapture{}
			failure = proofError()
		}
	}()
	if writeScanSnapshot(private, files) != nil {
		return result, proofError()
	}
	// Execute only the bytes validated through that descriptor, not a pathname
	// reopened after metadata/hash validation. The private directory is owned.
	verified := filepath.Join(private, ".govulncheck")
	outFile, e := os.OpenFile(verified, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if e != nil {
		return result, proofError()
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		outFile.Close()
		return result, proofError()
	}
	n, copyErr := io.Copy(outFile, io.LimitReader(f, stat.Size()+1))
	closeErr := outFile.Close()
	if copyErr != nil || closeErr != nil || n != stat.Size() {
		return result, proofError()
	}
	copyFile, e := openProofFile(verified)
	if e != nil {
		return result, proofError()
	}
	copied, e := hashNativeFile(copyFile)
	info, metadataError := buildinfo.Read(copyFile)
	copyFile.Close()
	if e != nil || copied != h || metadataError != nil || info.Path != "golang.org/x/vuln/cmd/govulncheck" || info.Main.Path != "golang.org/x/vuln" || info.Main.Version != "v1.1.4" {
		return result, proofError()
	}
	// Explicitly disable ambient Go workspaces/config and toolchain drift. Cache
	// locations and PATH are inherited; no shell or user-specified argv is run.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GOWORK=off", "GOENV=off", "GOTOOLCHAIN=go1.26.12",
		// The build settings of the image, not those of the collecting host.
		"GOOS=linux", "GOARCH=" + strings.TrimPrefix(string(target), "linux/"), "CGO_ENABLED=0"}
	start := time.Now()
	cmd := exec.CommandContext(bounded, verified, "-json", "./...")
	boundProofProcess(cmd)
	cmd.Dir = private
	cmd.Env = env
	cmd.WaitDelay = 3 * time.Second
	var out proofOutput
	out.limit = 8 << 20
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if cmd.Run() != nil || bounded.Err() != nil {
		return GovulnCapture{}, proofError()
	}
	for name, data := range files {
		f, e := openProofFile(filepath.Join(private, filepath.FromSlash(name)))
		if e != nil {
			return result, proofError()
		}
		got, e := hashNativeFile(f)
		f.Close()
		if e != nil || got != hashLab(data) {
			return result, proofError()
		}
	}
	// Parser also rejects malformed/truncated JSON and missing scan roots. The
	// signer supplies the disclosed module-only advisory list at signing time.
	if !bytes.Contains(out.data.Bytes(), []byte(`"SBOM"`)) {
		return GovulnCapture{}, proofError()
	}
	report, e := writeProofAsset(directory, out.data.Bytes())
	if e != nil {
		return GovulnCapture{}, e
	}
	exitCode := 0
	v := GovulnExecution{Schema: ProofVersion, Source: s.Source, Tool: "govulncheck", Version: "v1.1.4", Executable: h, Arguments: []string{"-json", "./..."}, Target: target, StartedUTC: start.UTC().Format(time.RFC3339Nano), FinishedUTC: time.Now().UTC().Format(time.RFC3339Nano), ExitCode: &exitCode, Stdout: report, SourceArchive: s.SourceArchive, HarnessSource: s.HarnessSource, Tree: tree}
	data, _ := json.Marshal(v)
	execution, e := writeProofAsset(directory, data)
	if e != nil {
		return GovulnCapture{}, e
	}
	return GovulnCapture{report, execution}, nil
}
