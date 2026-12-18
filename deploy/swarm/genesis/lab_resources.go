package genesis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

type CampaignResources struct {
	Process   string `json:"process"`
	Boot      string `json:"boot"`
	CPUTimeNS uint64 `json:"cpu_time_ns"`
	RSSBytes  uint64 `json:"rss_bytes"`
	FDs       uint64 `json:"fds"`
	DiskBytes uint64 `json:"disk_bytes"`
	FreeBytes uint64 `json:"free_bytes"`
	DBBytes   uint64 `json:"db_bytes"`
	WALBytes  uint64 `json:"wal_bytes"`
	Restarts  uint64 `json:"restarts"`
	OOMKilled bool   `json:"oom_killed"`
}

func (r *CampaignResources) valid() bool {
	return r != nil && digest.MatchString(r.Process) && digest.MatchString(r.Boot) && r.RSSBytes > 0 && r.RSSBytes <= 1<<44 && r.FDs > 0 && r.FDs <= 1000000 && r.DiskBytes > 0 && r.FreeBytes <= r.DiskBytes && r.DBBytes > 0
}

func (h *labHost) resourceSample(ctx context.Context, o LabObservation) (LabObservation, string) {
	if !h.dedicatedHost() || h.g.NativeHost.DataVolume == "" || h.controlPID <= 0 {
		return o, "guard_invalid"
	}
	c, err := h.cli.ContainerInspect(ctx, h.controlContainer, client.ContainerInspectOptions{})
	if err != nil {
		return o, "transport"
	}
	if c.Container.ID != h.controlContainer || c.Container.State == nil || !c.Container.State.Running || c.Container.State.Pid != h.controlPID {
		return o, "not_converged"
	}
	name, source := "", ""
	for _, m := range c.Container.Mounts {
		if m.Destination == "/var/lib/moduleos" {
			if name != "" || m.Type != "volume" || m.Name == "" {
				return o, "owner_mismatch"
			}
			name, source = m.Name, m.Source
		}
	}
	if name == "" {
		return o, "owner_mismatch"
	}
	v, err := h.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		return o, "transport"
	}
	identity := hashLab([]byte(v.Volume.Name + "|" + v.Volume.CreatedAt + "|" + v.Volume.Mountpoint))
	expectedVolume := h.g.NativeHost.DataVolume
	if h.native != nil {
		expectedVolume = h.native.activeVolume()
	}
	if v.Volume.Name != name || v.Volume.Mountpoint != source || v.Volume.Driver != "local" {
		return o, "owner_mismatch"
	}
	if identity != expectedVolume && (h.native == nil || len(v.Volume.Options) != 0 ||
		v.Volume.Labels["io.moduleos.genesis.run"] != h.g.RunID || !h.native.stagedRestoreVolume(name, identity)) {
		return o, "owner_mismatch"
	}
	if !labDirectoryOwnedBy(source, false, 0, 65532) {
		return o, "owner_mismatch"
	}
	reader := h.resourceReader
	if reader == nil {
		reader = readNativeResources
	}
	r, err := reader(ctx, h.controlPID, source)
	if err != nil {
		return o, "transport"
	}
	r.Process = o.ControlProcess
	r.Boot = o.Boot
	if c.Container.RestartCount < 0 {
		return o, "scope_invalid"
	}
	r.Restarts = uint64(c.Container.RestartCount)
	killed, reason := h.controlOOM(ctx)
	if reason != "ok" {
		return o, reason
	}
	r.OOMKilled = c.Container.State.OOMKilled || killed
	if !r.valid() {
		return o, "scope_invalid"
	}
	o.Resources = r
	return o, "ok"
}

// controlOOM reports a memory kill in any retained container of the control
// service. Swarm replaces a killed task, so the running container alone would
// hide a kill that happened between two samples.
func (h *labHost) controlOOM(ctx context.Context) (bool, string) {
	containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.id="+h.g.ControlServiceID)})
	if err != nil {
		return false, "transport"
	}
	for _, item := range containers.Items {
		if item.ID == h.controlContainer {
			continue
		}
		c, err := h.cli.ContainerInspect(ctx, item.ID, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue // the task history limit removed it
		}
		if err != nil || c.Container.State == nil {
			return false, "transport"
		}
		if c.Container.State.OOMKilled {
			return true, "ok"
		}
	}
	return false, "ok"
}

func parseProcResources(stat string, ticks uint64, pageSize int) (cpu, rss uint64, err error) {
	end := strings.LastIndex(stat, ")")
	if end < 0 || ticks == 0 || ticks > 10000 || pageSize <= 0 {
		return 0, 0, errors.New("resource_invalid")
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 22 {
		return 0, 0, errors.New("resource_invalid")
	}
	u, e1 := strconv.ParseUint(f[11], 10, 64)
	s, e2 := strconv.ParseUint(f[12], 10, 64)
	pages, e3 := strconv.ParseUint(f[21], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || u > math.MaxUint64-s || u+s > math.MaxUint64/1000000000 || pages > math.MaxUint64/uint64(pageSize) {
		return 0, 0, errors.New("resource_invalid")
	}
	return (u + s) * 1000000000 / ticks, pages * uint64(pageSize), nil
}
func resourceFileSize(root, name string, optional bool) (uint64, error) {
	f, err := os.Lstat(filepath.Join(root, name))
	if optional && os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil || !f.Mode().IsRegular() || f.Size() < 0 {
		return 0, errors.New("resource_file_invalid")
	}
	return uint64(f.Size()), nil
}
func resourceProcPath(pid int, name string) string { return fmt.Sprintf("/proc/%d/%s", pid, name) }
