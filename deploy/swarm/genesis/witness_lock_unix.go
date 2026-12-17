//go:build linux || darwin

package genesis

import (
	"errors"
	"os"
	"syscall"
)

func witnessLock(path string) (func() error, error) {
	fd, e := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), "witness-lock")
	s, e := f.Stat()
	if e != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("witness_lock_invalid")
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 || (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("witness_writer_conflict")
	}
	return f.Close, nil
}
