package genesis

import (
	"fmt"
	"os"
	"syscall"
)

// fileIdentity uses the filesystem identity, which Linux derives from the UUID on
// ext4 and btrfs.
func fileIdentity(f *os.File, s *syscall.Stat_t) string {
	var fs syscall.Statfs_t
	if syscall.Fstatfs(int(f.Fd()), &fs) != nil {
		return ""
	}
	return fmt.Sprint(fs.Fsid, s.Ino)
}
