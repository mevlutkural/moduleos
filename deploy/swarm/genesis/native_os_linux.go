//go:build linux

package genesis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Fixed systemd verbs, reachable only after the native machine/lease checks.
// No input is interpreted by a shell or used as an executable or unit name.
func nativeCommand(ctx context.Context, args ...string) (string, error) {
	c, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	cmd := exec.CommandContext(c, "/usr/bin/systemctl", args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = time.Second
	var out, errout labCapture
	cmd.Stdout = &out
	cmd.Stderr = &errout
	if cmd.Run() != nil || out.overflow || errout.overflow {
		return "", errors.New("native_unit_failed")
	}
	return strings.TrimSpace(out.buffer.String()), nil
}
func nativeUnitsReady(ctx context.Context) error {
	for _, u := range []string{"docker.service", "moduleos-genesis-agent.service"} {
		s, e := nativeCommand(ctx, "is-enabled", u)
		if e != nil || s != "enabled" {
			return errors.New("native_unit_not_enabled")
		}
	}
	if nativeUnitActive(ctx, "docker.service") != "active" || nativeUnitActive(ctx, "moduleos-genesis-agent.service") != "active" {
		return errors.New("native_unit_not_active")
	}
	restart, e := nativeCommand(ctx, "show", "moduleos-genesis-agent.service", "--property=Restart", "--value")
	if e != nil || (restart != "always" && restart != "on-failure") {
		return errors.New("native_agent_not_supervised")
	}
	return nil
}
func nativeUnitActive(ctx context.Context, unit string) string {
	if unit != "docker.service" && unit != "moduleos-genesis-agent.service" {
		return "unknown"
	}
	s, e := nativeCommand(ctx, "show", unit, "--property=ActiveState", "--value")
	if e != nil {
		return "unknown"
	}
	switch s {
	case "active", "inactive", "activating", "deactivating", "failed":
		return s
	}
	return "unknown"
}
func nativeUnitCommand(ctx context.Context, verb, run string) error {
	if !labRun.MatchString(run) {
		return errors.New("native_scope_invalid")
	}
	switch verb {
	case "restart_engine":
		// A bounded stop/start cycle gives the external controller a real down
		// observation. Stop socket activation too; a simple restart can complete
		// before any sample, or a Docker read can reactivate the daemon.
		_, e := nativeCommand(ctx, "--no-block", "stop", "docker.service", "docker.socket")
		return e
	case "start_engine":
		_, e := nativeCommand(ctx, "--no-block", "start", "docker.service")
		return e
	case "cancel_reboot":
		// A fired transient timer may already have disappeared; distinguish that
		// specific absence from a failed service-manager connection.
		u := "moduleos-" + run + "-reboot.timer"
		s, e := nativeCommand(ctx, "show", u, "--property=LoadState", "--value")
		if e != nil {
			return e
		}
		if s == "not-found" {
			return nil
		}
		if s != "loaded" {
			return errors.New("native_timer_unknown")
		}
		_, e = nativeCommand(ctx, "stop", u)
		return e
	case "reboot_guest":
		c, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		cmd := exec.CommandContext(c, "/usr/bin/systemd-run", "--unit=moduleos-"+run+"-reboot", "--on-active=1s", "--collect", "/usr/bin/systemctl", "--no-block", "reboot")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
		cmd.WaitDelay = time.Second
		var out, errout labCapture
		cmd.Stdout = &out
		cmd.Stderr = &errout
		if cmd.Run() != nil || out.overflow || errout.overflow {
			return errors.New("native_reboot_schedule_failed")
		}
		return nil
	}
	return errors.New("native_scope_invalid")
}
func nativeBoot() (string, error) {
	f, e := os.Open("/proc/sys/kernel/random/boot_id")
	if e != nil {
		return "", e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 129))
	s := strings.TrimSpace(string(b))
	if e != nil || len(b) > 128 || !uuidText.MatchString(s) {
		return "", errors.New("native_boot_invalid")
	}
	return hashLab([]byte(s)), nil
}
func nativeKernelArch() (string, error) {
	var u syscall.Utsname
	if syscall.Uname(&u) != nil {
		return "", nativeUnsupportedArch()
	}
	b := []byte{}
	for _, v := range u.Machine {
		if v == 0 {
			break
		}
		b = append(b, byte(v))
	}
	return string(b), nil
}
func nativeUnsupportedArch() error { return errors.New("native_architecture_unavailable") }
func nativeSameSocket(a, b string) bool {
	x, e := os.Stat(a)
	y, e2 := os.Stat(b)
	return e == nil && e2 == nil && x.Mode()&os.ModeSocket != 0 && y.Mode()&os.ModeSocket != 0 && os.SameFile(x, y)
}
func nativeSocketGroup(path string) error {
	s, e := os.Stat("/var/run/docker.sock")
	if e != nil || s.Mode()&os.ModeSocket == 0 {
		return errors.New("native_socket_invalid")
	}
	v, ok := s.Sys().(*syscall.Stat_t)
	if !ok || v.Gid == 0 {
		return errors.New("native_socket_group_invalid")
	}
	return os.Chown(path, 0, int(v.Gid))
}
func nativeDiskBound(path, journal string, maximum int64) error {
	if maximum < 64<<20 || maximum > 512<<20 || !labDirectoryOwnedBy(path, false, 0, 65532) || !labNoSymlinkDirectory(journal, true) {
		return errors.New("native_disk_invalid")
	}
	a, e := os.Stat(path)
	b, e2 := os.Stat(journal)
	root, e3 := os.Stat("/")
	if e != nil || e2 != nil || e3 != nil {
		return errors.New("native_disk_invalid")
	}
	x, ok := a.Sys().(*syscall.Stat_t)
	y, ok2 := b.Sys().(*syscall.Stat_t)
	z, ok3 := root.Sys().(*syscall.Stat_t)
	if !ok || !ok2 || !ok3 || x.Dev == y.Dev || x.Dev == z.Dev {
		return errors.New("native_disk_not_isolated")
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(path, &fs) != nil || fs.Type != 0xef53 || fs.Bsize <= 0 || fs.Blocks == 0 || fs.Blocks > uint64(maximum)/uint64(fs.Bsize) {
		return errors.New("native_disk_not_bounded_ext4")
	}
	return nil
}
func pressureName(run string) string { return run + "-pressure" }
func nativePressureCleared(root, run string) bool {
	if !labRun.MatchString(run) {
		return false
	}
	d, e := os.OpenRoot(root)
	if e != nil {
		return false
	}
	defer d.Close()
	_, e = d.Lstat(pressureName(run))
	return os.IsNotExist(e)
}
func nativePressureCreate(root, run string) (nativeFileIdentity, error) {
	if !labRun.MatchString(run) {
		return nativeFileIdentity{}, errors.New("native_scope_invalid")
	}
	d, e := os.OpenRoot(root)
	if e != nil {
		return nativeFileIdentity{}, e
	}
	defer d.Close()
	f, e := d.OpenFile(pressureName(run), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return nativeFileIdentity{}, e
	}
	defer f.Close()
	s, e := f.Stat()
	if e != nil {
		return nativeFileIdentity{}, e
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 || st.Nlink != 1 {
		return nativeFileIdentity{}, errors.New("native_pressure_owner")
	}
	if e = f.Sync(); e != nil {
		return nativeFileIdentity{}, e
	}
	if e = nativeSyncDirectory(root); e != nil {
		return nativeFileIdentity{}, e
	}
	return nativeFileIdentity{uint64(st.Dev), st.Ino}, nil
}
func nativePressureOpen(root, run string, id nativeFileIdentity) (*os.File, error) {
	if !labRun.MatchString(run) {
		return nil, errors.New("native_scope_invalid")
	}
	p := filepath.Join(root, pressureName(run))
	fd, e := syscall.Open(p, syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), "native-pressure")
	s, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, e
	}
	st, ok := s.Sys().(*syscall.Stat_t)
	if !ok || !s.Mode().IsRegular() || st.Uid != 0 || st.Nlink != 1 || uint64(st.Dev) != id.Device || st.Ino != id.Inode {
		f.Close()
		return nil, errors.New("native_pressure_changed")
	}
	return f, nil
}
func nativePressureFill(ctx context.Context, root, run string, id nativeFileIdentity, maximum int64) error {
	f, e := nativePressureOpen(root, run, id)
	if e != nil {
		return e
	}
	defer f.Close()
	b := make([]byte, 1<<20)
	var written int64
	for written <= maximum && ctx.Err() == nil {
		n, e := f.Write(b)
		written += int64(n)
		if errors.Is(e, syscall.ENOSPC) {
			return nil
		}
		if e != nil {
			return e
		}
		if n != len(b) {
			return io.ErrShortWrite
		}
		if e = f.Sync(); errors.Is(e, syscall.ENOSPC) {
			return nil
		} else if e != nil {
			return e
		}
	}
	return fmt.Errorf("native_enospc_not_observed")
}
func nativePressureExists(root, run string, id nativeFileIdentity) bool {
	f, e := nativePressureOpen(root, run, id)
	if e != nil {
		return false
	}
	f.Close()
	return true
}
func nativePressureRemove(root, run string, id nativeFileIdentity) error {
	f, e := nativePressureOpen(root, run, id)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	f.Close()
	d, e := os.OpenRoot(root)
	if e != nil {
		return e
	}
	defer d.Close()
	if e = d.Remove(pressureName(run)); e != nil {
		return e
	}
	return nativeSyncDirectory(root)
}
