package genesis

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Archives use repository-relative tar/tar.gz paths, not an arbitrary checkout.
// No links, devices, traversal, duplicate file or unbounded decompression. The
// harness may overlay only its explicitly reviewed public safety-tool paths.
func scanSnapshot(source, harness []byte) (map[string][]byte, string, error) {
	return scanSnapshotBudget(source, harness, 128<<20)
}
func scanSnapshotBudget(source, harness []byte, budget int64) (map[string][]byte, string, error) {
	files := map[string][]byte{}
	var total int64
	for index, raw := range [][]byte{source, harness} {
		var in io.Reader = bytes.NewReader(raw)
		if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
			g, e := gzip.NewReader(in)
			if e != nil {
				return nil, "", proofError()
			}
			defer g.Close()
			in = g
		}
		limit := &io.LimitedReader{R: in, N: budget + 1}
		tr := tar.NewReader(limit)
		seen := map[string]bool{}
		count := 0
		for {
			h, e := tr.Next()
			if limit.N <= 0 {
				return nil, "", proofError()
			}
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, "", proofError()
			}
			count++
			if count > 20000 {
				return nil, "", proofError()
			}
			if h.Typeflag == tar.TypeXGlobalHeader {
				continue
			}
			name := strings.TrimPrefix(h.Name, "./")
			name = strings.TrimSuffix(name, "/")
			if h.Typeflag == tar.TypeDir && (name == "" || name == ".") {
				continue
			}
			if name == "" || name != path.Clean(name) || strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") || name == ".git" || strings.HasPrefix(name, ".git/") || strings.HasPrefix(name, "temp/") {
				return nil, "", proofError()
			}
			if index == 1 && !strings.HasPrefix(name, "deploy/swarm/genesis/") && name != "deploy/swarm/genesis" && name != "deploy/swarm" && name != "deploy" && name != "deploy/swarm/operations" && name != "deploy/swarm/operations/relay.go" && name != "deploy/swarm/operations/relay_loopback_test.go" {
				return nil, "", proofError()
			}
			if h.Typeflag == tar.TypeDir {
				continue
			}
			if (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA) || seen[name] || h.Size < 0 || h.Size > 32<<20 || total+h.Size > 128<<20 {
				return nil, "", proofError()
			}
			data, e := io.ReadAll(io.LimitReader(tr, h.Size+1))
			if e != nil || int64(len(data)) != h.Size {
				return nil, "", proofError()
			}
			seen[name] = true
			total += h.Size
			files[name] = data
		}
		if count == 0 {
			return nil, "", proofError()
		}
		budget -= budget + 1 - limit.N
		if budget < 0 {
			return nil, "", proofError()
		}
	}
	if !bytes.Contains(files["go.mod"], []byte("module github.com/mevlutkural/moduleos\n")) {
		return nil, "", proofError()
	}
	keys := make([]string, 0, len(files))
	for name := range files {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	var canonical bytes.Buffer
	for _, name := range keys {
		canonical.WriteString(name)
		canonical.WriteByte(0)
		canonical.WriteString(hashLab(files[name]))
		canonical.WriteByte('\n')
	}
	return files, hashLab(canonical.Bytes()), nil
}
func (f *proofFiles) scanSnapshot(s CandidateProof) (map[string][]byte, string, error) {
	a, e := f.read(s.SourceArchive, 64<<20)
	if e != nil {
		return nil, "", e
	}
	b, e := f.read(s.HarnessSource, 64<<20)
	if e != nil {
		return nil, "", e
	}
	return scanSnapshot(a, b)
}
func writeScanSnapshot(root string, files map[string][]byte) error {
	for name, data := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if os.MkdirAll(filepath.Dir(p), 0700) != nil {
			return proofError()
		}
		f, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return proofError()
		}
		n, e := f.Write(data)
		ce := f.Close()
		if e != nil || ce != nil || n != len(data) {
			return proofError()
		}
	}
	return nil
}
