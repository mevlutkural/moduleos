//go:build darwin || linux

package genesis

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestEvidenceFileNeverWaitsForANamedPipe(t *testing.T) {
	dir := t.TempDir()
	pipe, regular := filepath.Join(dir, "pipe"), filepath.Join(dir, "evidence")
	if syscall.Mkfifo(pipe, 0600) != nil || os.WriteFile(regular, []byte("row\n"), 0600) != nil {
		t.Fatal("fixture")
	}
	done := make(chan error, 1)
	go func() { _, _, e := OpenEvidence(pipe); done <- e }()
	select {
	case e := <-done:
		if !errors.Is(e, ErrEvidence) {
			t.Fatal("named pipe accepted", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open waits for a writer")
	}
	if _, _, e := OpenEvidence(dir); e == nil {
		t.Fatal("directory accepted")
	}
	f, size, e := OpenEvidence(regular)
	if e != nil || size != 4 {
		t.Fatal(e, size)
	}
	f.Close()
	// Recovery also needs a private file that only this user could write.
	r, e := OpenRecoveryEvidence(regular)
	if e != nil {
		t.Fatal(e)
	}
	r.Close()
	if os.Chmod(regular, 0640) != nil {
		t.Fatal("fixture")
	}
	if _, e = OpenRecoveryEvidence(regular); e == nil {
		t.Fatal("shared transcript accepted for recovery")
	}
}
