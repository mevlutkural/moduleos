package genesis

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// Never-materialized absence is distinct from removal of a ledgered immutable
// service. It cannot replace a prior immutable service/container oracle.
func (h *labHost) neverMaterialized(ctx context.Context, r LabRequest, o LabObservation) (LabObservation, string) {
	if h.services[r.AppID] != "" {
		return o, "scope_invalid"
	}
	_, err := h.cli.ServiceInspect(ctx, "moduleos_"+r.Application, client.ServiceInspectOptions{})
	if !errdefs.IsNotFound(err) {
		if err != nil {
			return o, "transport"
		}
		return o, "not_converged"
	}
	containers, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.name=moduleos_"+r.Application)})
	if err != nil {
		return o, "transport"
	}
	if len(containers.Items) != 0 {
		return o, "not_converged"
	}
	o.Absent = true
	return o, "ok"
}

type markerLedger struct {
	Run   string `json:"run"`
	Mount string `json:"mount"`
	State string `json:"state"`
}

func saveMarkerLedger(g LabGuard, state string) error {
	data, _ := json.Marshal(markerLedger{g.RunID, hashLab([]byte(filepath.Join(g.AppRoot, g.RunID, "marker"))), state})
	path := filepath.Join(g.StateDir, "marker.json")
	flags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	if state != "intent" {
		path = filepath.Join(g.StateDir, "marker.next")
		if err := discardStaged(path); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = os.ErrInvalid
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if state != "intent" {
		if err = os.Rename(path, filepath.Join(g.StateDir, "marker.json")); err != nil {
			return err
		}
	}
	dir, err := os.Open(g.StateDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (h *labHost) cleanupMarker(ctx context.Context, r LabRequest, o LabObservation) (LabObservation, string) {
	// A removed API record is insufficient while any task/container still owns
	// the bind. Verify the full runtime absence first, with no foreign mutation.
	var reason string
	if h.services[r.AppID] != "" {
		o, reason = h.application(ctx, LabRequest{Action: LabAbsent, Application: r.Application, AppID: r.AppID}, o)
	} else {
		o, reason = h.neverMaterialized(ctx, r, o)
	}
	if reason != "ok" || !o.Absent {
		return o, reason
	}
	if h.recovery {
		// Never prepared, or removed by an earlier recovery: nothing is left.
		_, ledgerErr := os.Lstat(filepath.Join(h.g.StateDir, "marker.json"))
		_, rootErr := os.Lstat(filepath.Join(h.g.AppRoot, h.g.RunID))
		if os.IsNotExist(rootErr) && (ledgerErr == nil || os.IsNotExist(ledgerErr)) {
			return o, "ok"
		}
	}
	data, err := privateLabRead(filepath.Join(h.g.StateDir, "marker.json"), 4096)
	var ledger markerLedger
	path := filepath.Join(h.g.AppRoot, h.g.RunID, "marker")
	if err != nil || strict(data, &ledger) != nil || ledger.Run != h.g.RunID || ledger.Mount != hashLab([]byte(path)) {
		return o, "scope_invalid"
	}
	if h.recovery {
		// The agent may have stopped between two directory operations. An
		// intent alone does not prove that the agent created the directory.
		if ledger.State != "created" && ledger.State != "prepared" || !labNoSymlinkDirectory(filepath.Dir(path), false) {
			return o, "scope_invalid"
		}
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			return h.removeMarkerRun(ledger, o)
		}
		// Only an unfinished directory may still belong to the agent itself.
		if !labMarkerDirectory(path) && (ledger.State != "created" || !labNoSymlinkDirectory(path, false)) {
			return o, "scope_invalid"
		}
	} else if ledger.State != "prepared" || !labMarkerDirectory(path) {
		return o, "scope_invalid"
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return o, "internal"
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return o, "internal"
	}
	entries, readErr := f.ReadDir(2)
	f.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return o, "internal"
	}
	if len(entries) > 1 {
		return o, "scope_invalid"
	}
	if len(entries) == 1 {
		// Nothing can be seeded before the directory is recorded as prepared.
		if ledger.State != "prepared" {
			return o, "scope_invalid"
		}
		info, err := root.Lstat("marker")
		if entries[0].Name() != "marker" || err != nil || !info.Mode().IsRegular() {
			return o, "scope_invalid"
		}
		if root.Remove("marker") != nil {
			return o, "internal"
		}
	}
	// Only the exact two new directories, never RemoveAll or an arbitrary path.
	parent, err := os.OpenRoot(filepath.Join(h.g.AppRoot, h.g.RunID))
	if err != nil {
		return o, "internal"
	}
	defer parent.Close()
	if parent.Remove("marker") != nil {
		return o, "internal"
	}
	return h.removeMarkerRun(ledger, o)
}

// removeMarkerRun removes the run directory once it is empty.
func (h *labHost) removeMarkerRun(ledger markerLedger, o LabObservation) (LabObservation, string) {
	appRoot, err := os.OpenRoot(h.g.AppRoot)
	if err != nil {
		return o, "internal"
	}
	defer appRoot.Close()
	if appRoot.Remove(h.g.RunID) != nil {
		return o, "internal"
	}
	dir, err := os.Open(h.g.AppRoot)
	if err != nil {
		return o, "internal"
	}
	err = dir.Sync()
	dir.Close()
	if err != nil {
		return o, "internal"
	}
	o.Mount = ledger.Mount
	return o, "ok"
}
