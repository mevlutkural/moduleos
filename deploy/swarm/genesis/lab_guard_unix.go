//go:build linux || darwin

package genesis

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func openProofFile(path string) (*os.File, error) {
	fd, e := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	return os.NewFile(uintptr(fd), "proof-asset"), nil
}
func openProofRoot(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

func privateProofInfo(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && (st.Uid == 0 || st.Uid == uint32(os.Geteuid()))
}
func boundProofProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if e == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return e
	}
}

func privateLabRead(path string, limit int64) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("lab_private_file_invalid")
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("lab_private_file_invalid")
	}
	f := os.NewFile(uintptr(fd), "lab-private")
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || after.Mode().Perm()&0077 != 0 || after.Size() > limit {
		return nil, errors.New("lab_private_file_invalid")
	}
	st, ok := after.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 || (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) {
		return nil, errors.New("lab_private_file_invalid")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("lab_private_file_invalid")
	}
	return data, nil
}
func LoadLabGuard(path string) (LabGuard, error) {
	data, err := privateLabRead(path, 16384)
	var g LabGuard
	if err != nil || strict(data, &g) != nil || !g.validate() {
		return LabGuard{}, errors.New("lab_guard_invalid")
	}
	return g, nil
}

func labNoSymlinkDirectory(path string, private bool) bool {
	return labDirectoryOwnedBy(path, private, 0, uint32(os.Geteuid()))
}

func labMarkerDirectory(path string) bool {
	return labDirectoryOwnedBy(path, false, 65532)
}

func labDirectoryOwnedBy(path string, private bool, owners ...uint32) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	current := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(path, current), current) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (private && info.Mode().Perm()&0077 != 0) {
		return false
	}
	for _, uid := range owners {
		if st.Uid == uid {
			return true
		}
	}
	return false
}

func openLabGlobalLock() (func() error, error) {
	fd, err := syscall.Open("/run/moduleos-genesis-agent.lock", syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, errors.New("lab_writer_conflict")
	}
	f := os.NewFile(uintptr(fd), "lab-host-lock")
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("lab_writer_conflict")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 || st.Nlink != 1 || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("lab_writer_conflict")
	}
	return f.Close, nil
}

type diskLabJournal struct {
	dir, run   string
	lock       *os.File
	state      labLease
	allowReads bool
}
type labLease struct {
	Run      string    `json:"run"`
	Session  string    `json:"session"`
	Sequence uint64    `json:"sequence"`
	Request  string    `json:"request"`
	Pending  bool      `json:"pending"`
	Action   LabAction `json:"action,omitempty"`
	Recovery bool      `json:"recovery,omitempty"` // only cleanup may follow
}

func openLabJournal(g LabGuard) (*diskLabJournal, error) {
	if !labNoSymlinkDirectory(g.StateDir, true) {
		return nil, errors.New("lab_journal_invalid")
	}
	fd, err := syscall.Open(filepath.Join(g.StateDir, "writer.lock"), syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, errors.New("lab_journal_invalid")
	}
	f := os.NewFile(uintptr(fd), "lab-lock")
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("lab_writer_conflict")
	}
	j := &diskLabJournal{dir: g.StateDir, run: g.RunID, lock: f, allowReads: g.Faults != nil}
	path := filepath.Join(g.StateDir, "lease.json")
	if _, err := os.Lstat(path); err == nil {
		data, err := privateLabRead(path, 4096)
		if err != nil || strict(data, &j.state) != nil || j.state.Run != g.RunID || !digest.MatchString(j.state.Session) || !digest.MatchString(j.state.Request) || j.state.Sequence == 0 {
			j.close()
			return nil, errors.New("lab_journal_invalid")
		}
		if j.allowReads && j.state.Action == "" {
			j.close()
			return nil, errors.New("lab_journal_invalid")
		}
	} else if !os.IsNotExist(err) {
		j.close()
		return nil, errors.New("lab_journal_invalid")
	}
	return j, nil
}
func (j *diskLabJournal) persist() error {
	data, _ := json.Marshal(j.state)
	if discardStaged(filepath.Join(j.dir, "lease.next")) != nil {
		return errors.New("lab_journal_invalid")
	}
	f, err := os.OpenFile(filepath.Join(j.dir, "lease.next"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("lab_journal_invalid")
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
		return errors.New("lab_journal_invalid")
	}
	if os.Rename(filepath.Join(j.dir, "lease.next"), filepath.Join(j.dir, "lease.json")) != nil {
		return errors.New("lab_journal_invalid")
	}
	dir, err := os.Open(j.dir)
	if err != nil {
		return errors.New("lab_journal_invalid")
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return errors.New("lab_journal_invalid")
	}
	return nil
}
func (j *diskLabJournal) begin(r LabRequest, request string) string {
	if r.RunID != j.run || !r.validate(j.run) {
		return "scope_invalid"
	}
	session := hashLab([]byte(r.Session))
	if r.Action == LabRecover {
		// The previous writer loses its lease for good: its next request is a
		// conflict, so it cannot finish or qualify beside this session.
		if r.Sequence != 1 || j.state.Session == session {
			return "sequence_invalid"
		}
		j.state = labLease{Run: r.RunID, Session: session, Sequence: 1, Request: request, Pending: true, Action: r.Action, Recovery: true}
		if j.persist() != nil {
			return "journal_invalid"
		}
		return "ok"
	}
	if j.state.Run != "" && (j.state.Run != r.RunID || j.state.Session != session) {
		return "lease_conflict"
	}
	if j.state.Recovery && !labRecoveryAction(r.Action) {
		return "scope_invalid"
	}
	readGap := j.allowReads && labReadOnly(r.Action) && r.Sequence > j.state.Sequence && (!j.state.Pending || labReadOnly(j.state.Action))
	if (j.state.Pending || r.Sequence != j.state.Sequence+1) && !readGap {
		return "sequence_invalid"
	}
	j.state = labLease{Run: r.RunID, Session: session, Sequence: r.Sequence, Request: request, Pending: true, Action: r.Action, Recovery: j.state.Recovery}
	if j.persist() != nil {
		return "journal_invalid"
	}
	return "ok"
}
func (j *diskLabJournal) finish(_ labEnvelope) error {
	if !j.state.Pending {
		return errors.New("lab_journal_invalid")
	}
	j.state.Pending = false
	if err := j.persist(); err != nil {
		j.state.Pending = true
		return err
	}
	return nil
}
func (j *diskLabJournal) recovering() bool { return j.state.Recovery }
func (j *diskLabJournal) close() error {
	if j.lock == nil {
		return nil
	}
	err := j.lock.Close()
	j.lock = nil
	return err
}
