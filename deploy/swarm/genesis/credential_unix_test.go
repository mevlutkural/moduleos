//go:build darwin || linux

package genesis

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateCredentialFileAndReadOnlyFD(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	key := strings.Repeat("k", 64)
	if os.WriteFile(path, []byte(key+"\r\n"), 0600) != nil {
		t.Fatal("key fixture")
	}
	credential, err := CredentialFile(path)
	if err != nil || credential.value != key {
		t.Fatal("private file rejected")
	}
	data, _ := json.Marshal(credential)
	if strings.Contains(string(data), key) || strings.Contains(fmt.Sprintf("%+v %#v %s", credential, credential, credential), key) {
		t.Fatal("credential formatting leaked")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if c, err := CredentialFD(int(f.Fd())); err != nil || c.value != key {
		t.Fatal("readonly FD rejected")
	}
	if _, err := CredentialFD(int(f.Fd())); err == nil {
		t.Fatal("nonzero offset accepted")
	}
	rw, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if _, err := CredentialFD(int(rw.Fd())); err == nil {
		t.Fatal("writable FD accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if os.Symlink(path, link) != nil {
		t.Fatal("symlink fixture")
	}
	if _, err := CredentialFile(link); err == nil {
		t.Fatal("symlink credential accepted")
	}
	hard := filepath.Join(t.TempDir(), "hard")
	if os.Link(path, hard) != nil {
		t.Fatal("hardlink fixture")
	}
	if _, err := CredentialFile(path); err == nil {
		t.Fatal("hardlinked credential accepted")
	}
	if os.Remove(hard) != nil {
		t.Fatal("hardlink cleanup")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if _, err := CredentialFD(int(reader.Fd())); err == nil {
		t.Fatal("blocking pipe accepted as credential source")
	}
	if os.Chmod(path, 0644) != nil {
		t.Fatal("permissions fixture")
	}
	if _, err := CredentialFile(path); err == nil {
		t.Fatal("public key file accepted")
	}
}

func TestCredentialBoundsAndUnsafeInputs(t *testing.T) {
	for _, key := range []string{"", strings.Repeat("x", 31), strings.Repeat("x", 4097), strings.Repeat("x", 64) + "\n\n", strings.Repeat("x", 64) + "\x00"} {
		path := filepath.Join(t.TempDir(), "key")
		if os.WriteFile(path, []byte(key), 0600) != nil {
			t.Fatal("fixture")
		}
		if _, err := CredentialFile(path); err == nil {
			t.Fatal("invalid credential accepted")
		}
	}
	for _, fd := range []int{-1, 0, 1, 2, 999999} {
		if _, err := CredentialFD(fd); err == nil {
			t.Fatal("unsafe descriptor accepted")
		}
	}
	if _, err := CredentialFile(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
}
