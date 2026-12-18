package genesis

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func proofTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for name, value := range files {
		if e := w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(value)), Typeflag: tar.TypeReg}); e != nil {
			t.Fatal(e)
		}
		w.Write([]byte(value))
	}
	if w.Close() != nil {
		t.Fatal("tar")
	}
	return b.Bytes()
}
func (m *proofModel) execution(t *testing.T, code int) GovulnExecution {
	t.Helper()
	a, e := os.ReadFile(filepath.Join(m.dir, "sha256-"+strings.TrimPrefix(m.s.SourceArchive.Digest, "sha256:")))
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(m.dir, "sha256-"+strings.TrimPrefix(m.s.HarnessSource.Digest, "sha256:")))
	if e != nil {
		t.Fatal(e)
	}
	_, tree, e := scanSnapshot(a, b)
	if e != nil {
		t.Fatal(e)
	}
	return GovulnExecution{Schema: ProofVersion, Source: m.g.Source, Tool: "govulncheck", Version: "v1.1.4", Executable: testDigest("scanner"), Arguments: []string{"-json", "./..."}, Target: LinuxAMD64, StartedUTC: m.at.Add(-time.Minute).Format(time.RFC3339Nano), FinishedUTC: m.at.Format(time.RFC3339Nano), ExitCode: &code, Stdout: m.a.Govulncheck, SourceArchive: m.s.SourceArchive, HarnessSource: m.s.HarnessSource, Tree: tree}
}
func TestScannerSnapshotRefusesTraversalLinksForeignOverlayAndChangedInputs(t *testing.T) {
	source := proofTar(t, map[string]string{"go.mod": "module github.com/mevlutkural/moduleos\n", "apps/control-plane/model.go": "package model\n"})
	harness := proofTar(t, map[string]string{"deploy/swarm/genesis/model.go": "package genesis\n"})
	files, tree, e := scanSnapshot(source, harness)
	if e != nil || len(files) != 3 || !digest.MatchString(tree) {
		t.Fatal(e)
	}
	for _, p := range []string{"../outside", "/outside", "deploy/swarm/genesis/../../go.mod", "go.mod", "apps/control-plane/model.go"} {
		if _, _, e := scanSnapshot(source, proofTar(t, map[string]string{p: "foreign"})); e == nil {
			t.Fatal("unsafe snapshot accepted", p)
		}
	}
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	w.WriteHeader(&tar.Header{Name: "deploy/swarm/genesis/link", Linkname: "/outside", Typeflag: tar.TypeSymlink})
	w.Close()
	if _, _, e := scanSnapshot(source, b.Bytes()); e == nil {
		t.Fatal("link accepted")
	}
	_, changed, e := scanSnapshot(source, proofTar(t, map[string]string{"deploy/swarm/genesis/model.go": "different source"}))
	if e != nil || changed == tree {
		t.Fatal("harness content not bound")
	}
}

func TestCompressedTarMetadataCountsAgainstExpansionBudget(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	value := "module github.com/mevlutkural/moduleos\n"
	if e := tw.WriteHeader(&tar.Header{Name: "go.mod", Mode: 0600, Size: int64(len(value)), PAXRecords: map[string]string{"comment": strings.Repeat("x", 32<<10)}}); e != nil {
		t.Fatal(e)
	}
	tw.Write([]byte(value))
	tw.Close()
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	gz.Write(raw.Bytes())
	gz.Close()
	harness := proofTar(t, map[string]string{"deploy/swarm/genesis/model.go": "package genesis\n"})
	if _, _, e := scanSnapshotBudget(compressed.Bytes(), harness, 4096); e == nil {
		t.Fatal("tar metadata bypassed decompression bound")
	}
}
func TestScannerExecutionMustBeFreshAndBindBothActualArchives(t *testing.T) {
	m := newProofModel(t)
	v := m.execution(t, 0)
	if !validGovulnExecution(v, m.s, m.a.Govulncheck, v.Tree, m.at, m.at.Add(time.Minute)) {
		t.Fatal("valid capture rejected")
	}
	for _, edit := range []func(*GovulnExecution){func(v *GovulnExecution) { v.ExitCode = nil }, func(v *GovulnExecution) { v.HarnessSource.Digest = testDigest("different") }, func(v *GovulnExecution) { v.SourceArchive.Digest = testDigest("different") }, func(v *GovulnExecution) { v.Tree = testDigest("different") }, func(v *GovulnExecution) {
		v.StartedUTC = m.at.Add(-26 * time.Hour).Format(time.RFC3339Nano)
		v.FinishedUTC = m.at.Add(-25 * time.Hour).Format(time.RFC3339Nano)
	}, func(v *GovulnExecution) {
		v.StartedUTC = m.at.Add(time.Minute).Format(time.RFC3339Nano)
		v.FinishedUTC = m.at.Add(2 * time.Minute).Format(time.RFC3339Nano)
	}} {
		x := v
		edit(&x)
		if validGovulnExecution(x, m.s, m.a.Govulncheck, v.Tree, m.at, m.at.Add(time.Minute)) {
			t.Fatal("stale/different capture accepted")
		}
	}
}
