package genesis

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

func (h *labHost) dedicatedHost() bool {
	if !h.g.NativeHost.valid() {
		return false
	}
	if h.nativeHost != nil {
		return h.nativeHost()
	}
	name, err := os.Hostname()
	if err != nil || name != h.g.NativeHost.Name {
		return false
	}
	f, err := os.Open("/etc/machine-id")
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil || len(data) > 128 {
		return false
	}
	id := strings.TrimSpace(string(data))
	return regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(id) && hashLab([]byte(id)) == h.g.NativeHost.Machine
}

func (h *labHost) stopControl(ctx context.Context, action LabAction, o LabObservation) (LabObservation, string) {
	if !h.dedicatedHost() || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(h.controlContainer) {
		return o, "guard_invalid"
	}
	// Exactly one signal per named case/run, persisted before signalling. An
	// interrupted/unknown acceptance cannot be retried against a replacement.
	data, _ := json.Marshal(struct {
		Run       string    `json:"run"`
		Action    LabAction `json:"action"`
		Container string    `json:"container"`
		Process   string    `json:"process"`
	}{h.g.RunID, action, h.controlContainer, o.ControlProcess})
	f, err := os.OpenFile(filepath.Join(h.g.StateDir, string(action)+".json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return o, "scope_invalid"
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return o, "journal_invalid"
	}
	dir, err := os.Open(h.g.StateDir)
	if err != nil {
		return o, "journal_invalid"
	}
	err = dir.Sync()
	dir.Close()
	if err != nil {
		return o, "journal_invalid"
	}
	signal := "SIGKILL"
	if action == LabControlTerm {
		signal = "SIGTERM"
	}
	o.ControlSignalUTC = time.Now().UTC().Format(time.RFC3339Nano)
	if _, err = h.cli.ContainerKill(ctx, h.controlContainer, client.ContainerKillOptions{Signal: signal}); err != nil {
		return o, "transport"
	}
	for ctx.Err() == nil {
		c, err := h.cli.ContainerInspect(ctx, h.controlContainer, client.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			o.ControlStopped = true
			o.ControlStoppedUTC = time.Now().UTC().Format(time.RFC3339Nano)
			return o, "ok"
		}
		if err != nil {
			return o, "transport"
		}
		if c.Container.ID != h.controlContainer || c.Container.Config == nil || c.Container.Config.Labels["com.docker.swarm.service.id"] != h.g.ControlServiceID {
			return o, "owner_mismatch"
		}
		if c.Container.State != nil && !c.Container.State.Running {
			o.ControlStopped = true
			o.ControlStoppedUTC = time.Now().UTC().Format(time.RFC3339Nano)
			o.ControlExitKnown = true
			o.ControlExitCode = c.Container.State.ExitCode
			return o, "ok"
		}
		t := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	return o, "deadline"
}
