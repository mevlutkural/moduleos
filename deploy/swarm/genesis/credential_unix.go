//go:build darwin || linux

package genesis

import (
	"bytes"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode"
)

// OpenEvidence opens a bounded regular evidence file. It never blocks, so a
// named pipe is refused instead of waiting for a writer.
func OpenEvidence(path string) (*os.File, int64, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, ErrEvidence
	}
	f := os.NewFile(uintptr(fd), "evidence")
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > MaxCampaignEvidence {
		f.Close()
		return nil, 0, ErrEvidence
	}
	return f, info.Size(), nil
}

func CredentialFile(path string) (Credential, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return Credential{}, ErrCredential
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return Credential{}, ErrCredential
	}
	f := os.NewFile(uintptr(fd), "credential")
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return Credential{}, ErrCredential
	}
	return readCredential(f)
}

// CredentialFD duplicates, verifies and consumes a read-only regular inherited
// descriptor at offset zero. It never closes the caller's original descriptor.
func CredentialFD(fd int) (Credential, error) {
	if fd < 3 {
		return Credential{}, ErrCredential
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	if errno != 0 || flags&syscall.O_ACCMODE != syscall.O_RDONLY {
		return Credential{}, ErrCredential
	}
	copy, err := syscall.Dup(fd)
	if err != nil {
		return Credential{}, ErrCredential
	}
	syscall.CloseOnExec(copy)
	f := os.NewFile(uintptr(copy), "credential")
	defer f.Close()
	position, err := f.Seek(0, io.SeekCurrent)
	if err != nil || position != 0 {
		return Credential{}, ErrCredential
	}
	return readCredential(f)
}

func readCredential(f *os.File) (Credential, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return Credential{}, ErrCredential
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) {
		return Credential{}, ErrCredential
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return Credential{}, ErrCredential
	}
	if bytes.HasSuffix(data, []byte("\r\n")) {
		data = data[:len(data)-2]
	} else if bytes.HasSuffix(data, []byte("\n")) {
		data = data[:len(data)-1]
	}
	if len(data) < 32 || strings.IndexFunc(string(data), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return Credential{}, ErrCredential
	}
	return Credential{value: string(data)}, nil
}
