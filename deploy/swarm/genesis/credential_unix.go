//go:build darwin || linux

package genesis

import (
	"bytes"
	"errors"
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

// OpenRecoveryEvidence also requires a private file of this user or root,
// because recovery deletes what the transcript names. It holds the lock of the
// writing controller, so the transcript is final and no controller is alive.
func OpenRecoveryEvidence(path string) (*RecoveryEvidence, error) {
	f, _, err := OpenEvidence(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		if s, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().Perm()&0077 == 0 && s.Nlink == 1 && (s.Uid == 0 || s.Uid == uint32(os.Geteuid())) {
			if err = LockEvidence(f); err == nil && EvidenceID(f) != "" {
				return &RecoveryEvidence{f}, nil
			}
			f.Close()
			if err == nil {
				err = ErrEvidence
			}
			return nil, err
		}
	}
	f.Close()
	return nil, ErrEvidence
}

// LockEvidence gives one process the transcript and with it the API resources of
// its run. The kernel releases the lock when the file closes or the process dies.
func LockEvidence(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrEvidenceHeld
	}
	if err != nil {
		return ErrEvidence
	}
	return nil
}

// EvidenceID names the file itself. A copy has another one, because the lock on
// the original does not cover a copy. It must survive a reboot of the host.
func EvidenceID(f *os.File) string {
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	s, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fileIdentity(f, s)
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
