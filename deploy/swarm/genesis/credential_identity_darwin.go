package genesis

import (
	"fmt"
	"os"
	"syscall"
)

// fileIdentity uses the creation time, because the filesystem identity of APFS
// contains a device number that can change with a reboot.
func fileIdentity(_ *os.File, s *syscall.Stat_t) string {
	return fmt.Sprint(s.Birthtimespec.Nano(), s.Ino)
}
