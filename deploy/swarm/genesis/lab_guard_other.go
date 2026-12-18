//go:build !linux && !darwin

package genesis

import (
	"errors"
	"os"
	"os/exec"
)

func openProofFile(string) (*os.File, error) { return nil, errors.New("lab_host_unsupported") }
func openProofRoot(*os.Root, string) (*os.File, error) {
	return nil, errors.New("lab_host_unsupported")
}
func privateProofInfo(os.FileInfo) bool { return false }
func boundProofProcess(*exec.Cmd)       {}

func LoadLabGuard(string) (LabGuard, error)        { return LabGuard{}, errors.New("lab_host_unsupported") }
func openLabJournal(LabGuard) (labJournal, error)  { return nil, errors.New("lab_host_unsupported") }
func labNoSymlinkDirectory(string, bool) bool      { return false }
func labMarkerDirectory(string) bool               { return false }
func privateLabRead(string, int64) ([]byte, error) { return nil, errors.New("lab_host_unsupported") }
func openLabGlobalLock() (func() error, error)     { return nil, errors.New("lab_host_unsupported") }
