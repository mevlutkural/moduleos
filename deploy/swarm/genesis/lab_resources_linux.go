//go:build linux

package genesis

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readNativeResources(parent context.Context, pid int, volume string) (*CampaignResources, error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/getconf", "CLK_TCK")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = time.Second
	var out, stderr labCapture
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if cmd.Run() != nil || out.overflow || stderr.overflow {
		return nil, errors.New("resource_clock_invalid")
	}
	ticks, err := strconv.ParseUint(strings.TrimSpace(out.buffer.String()), 10, 64)
	if err != nil {
		return nil, errors.New("resource_clock_invalid")
	}
	f, err := os.Open(resourceProcPath(pid, "stat"))
	if err != nil {
		return nil, errors.New("resource_proc_invalid")
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	f.Close()
	if err != nil || len(data) > 8192 {
		return nil, errors.New("resource_proc_invalid")
	}
	cpu, rss, err := parseProcResources(string(data), ticks, os.Getpagesize())
	if err != nil {
		return nil, err
	}
	fd, err := os.Open(resourceProcPath(pid, "fd"))
	if err != nil {
		return nil, errors.New("resource_fd_invalid")
	}
	entries, readErr := fd.ReadDir(100001)
	fd.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) || len(entries) > 100000 {
		return nil, errors.New("resource_fd_invalid")
	}
	var fs syscall.Statfs_t
	if syscall.Statfs(volume, &fs) != nil || fs.Bsize <= 0 || fs.Blocks == 0 || fs.Bavail > fs.Blocks || uint64(fs.Bsize) > math.MaxUint64/fs.Blocks {
		return nil, errors.New("resource_disk_invalid")
	}
	db, err := resourceFileSize(volume, "moduleos.db", false)
	if err != nil {
		return nil, err
	}
	wal, err := resourceFileSize(volume, "moduleos.db-wal", true)
	if err != nil {
		return nil, err
	}
	return &CampaignResources{CPUTimeNS: cpu, RSSBytes: rss, FDs: uint64(len(entries)), DiskBytes: fs.Blocks * uint64(fs.Bsize), FreeBytes: fs.Bavail * uint64(fs.Bsize), DBBytes: db, WALBytes: wal}, nil
}
