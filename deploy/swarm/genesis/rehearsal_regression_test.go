package genesis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Models timer delivery lag: the absolute deadline is real and fixed, while
// Err/Done have not yet received the deadline callback. No production bypass.
type delayedReadDeadline struct {
	context.Context
	expires     time.Time
	delaySecond bool
	calls       atomic.Int32
}

func (c *delayedReadDeadline) Deadline() (time.Time, bool) { return c.expires, true }
func (c *delayedReadDeadline) Err() error {
	if c.calls.Add(1) == 2 && c.delaySecond {
		time.Sleep(max(0, time.Until(c.expires)+5*time.Millisecond))
	}
	return nil
}

func TestReadStateDeadlineDoesNotDependOnTimerCallback(t *testing.T) {
	for _, delaySecond := range []bool{false, true} {
		ctx := &delayedReadDeadline{Context: context.Background(), expires: time.Now().Add(-time.Second), delaySecond: delaySecond}
		if delaySecond {
			ctx.expires = time.Now().Add(30 * time.Millisecond)
		}
		var mu sync.Mutex
		if err := lockReadState(ctx, &mu); !errors.Is(err, context.DeadlineExceeded) {
			if err == nil {
				mu.Unlock()
			}
			t.Fatal("late slot admitted before timer callback", err)
		}
		if !mu.TryLock() {
			t.Fatal("late acquisition did not release state mutex")
		}
		mu.Unlock()
	}
	ctx := &delayedReadDeadline{Context: context.Background(), expires: time.Now().Add(30 * time.Millisecond)}
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- lockReadState(ctx, &mu) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("contended read retained slot waiting for delayed callback")
	}
}

func TestForeignConflictOptionalButStrict(t *testing.T) {
	for _, tc := range []struct {
		body          string
		conflict, bad bool
	}{
		{`{"id":"` + fixtureUUID + `","observed_state":"reconciling"}`, false, false},
		{`{"id":"` + fixtureUUID + `","reconcile_error_code":"ownership_conflict"}`, true, false},
		{`{"id":"other"}`, false, true},
		{`{"id":"` + fixtureUUID + `","reconcile_error_code":null}`, false, true},
		{`{"id":"` + fixtureUUID + `","reconcile_error_code":123}`, false, true},
		{`{"id":"` + fixtureUUID + `","reconcile_error_code":{}}`, false, true},
		{`{"id":"` + fixtureUUID + `","id":"` + fixtureUUID + `"}`, false, true},
		{`{"id":"` + fixtureUUID + `"`, false, true},
	} {
		got, err := foreignConflict([]byte(tc.body), fixtureUUID)
		if got != tc.conflict || (err != nil) != tc.bad {
			t.Fatalf("optional/strict ownership state: %v %v", got, err)
		}
	}
	o, m := liveModelOptions(t, "foreign_pending")
	r := RunLiveCases(context.Background(), o, io.Discard)
	if r.End != "completed_subset" || m.foreignReads < 3 || m.foreign {
		t.Fatal("pending omission prematurely aborted ownership proof", r.End)
	}
}

func TestBaselineSlowNetworkDoesNotHoldAppStateMutex(t *testing.T) {
	for _, labIO := range []bool{false, true} {
		t.Run(fmt.Sprint(labIO), func(t *testing.T) {
			b, _ := regressionRuntime(t, "")
			app := b.http.apps[0]
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			client := b.http.client
			if labIO {
				client = b.lab.client
			}
			base := client.Transport
			var intercepted atomic.Bool
			client.Transport = proofRoundTrip(func(r *http.Request) (*http.Response, error) {
				if intercepted.CompareAndSwap(false, true) {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return base.RoundTrip(r)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := b.baselineFor(ctx, BaselineEarly, func(CampaignEvent) error { return nil })
				done <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("no baseline IO")
			}
			readCtx, stop := context.WithTimeout(ctx, 500*time.Millisecond)
			defer stop()
			rows := b.http.execute(readCtx, controllerJob{lane: ReadLane, slot: 1})
			if len(rows) != 1 || rows[0].Status != "healthy" {
				unblock()
				cancel()
				<-done
				t.Fatal("baseline network IO blocked read", labIO, rows)
			}
			// Mutation exclusion remains active even though state reads are free.
			if app.mutationMu.TryLock() {
				app.mutationMu.Unlock()
				t.Fatal("baseline lost mutation exclusion")
			}
			unblock()
			if err := <-done; err != nil {
				t.Fatal("baseline failed after bounded IO release", err)
			}
		})
	}
}

func TestReadStateLockWaitHonorsDeadlineAndCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelled), func(t *testing.T) {
			b, _ := regressionRuntime(t, "")
			a := b.http.apps[0]
			a.mu.Lock()
			defer a.mu.Unlock()
			ctx, stop := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer stop()
			if cancelled {
				stop()
			}
			var calls atomic.Int32
			b.http.setObserver(func(string, string, []byte, string, string, string, apiResponse) error { calls.Add(1); return nil })
			defer b.http.setObserver(nil)
			done := make(chan []ControllerRow, 1)
			go func() { done <- b.http.execute(ctx, controllerJob{lane: ReadLane, slot: 1}) }()
			select {
			case rows := <-done:
				want := string(TimedOut)
				if cancelled {
					want = string(ProbeCancelled)
				}
				if len(rows) != 1 || rows[0].Status != want || calls.Load() != 0 {
					t.Fatal("expired read reached API or lost status", rows)
				}
			case <-time.After(time.Second):
				t.Fatal("read worker retained slot after deadline while mutex stayed locked")
			}
		})
	}
	var mu sync.Mutex
	if lockReadState(context.Background(), &mu) != nil {
		t.Fatal("uncontended lock refused")
	}
	mu.Unlock()
}

func regressionRuntime(t *testing.T, mode string) (*campaignRuntime, *liveModel) {
	t.Helper()
	o, m := liveModelOptions(t, mode)
	b := newCampaignRuntime(ControllerOptions{Mode: ControllerFullRehearsal, Disposable: true, BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Credential: o.APIKey, RequestTimeout: time.Second, FixtureImage: o.Guard.FixtureA, CandidateManifest: imageDigest(o.Guard.CandidateReference), Campaign: &CampaignInputs{Guard: o.Guard, LabBase: o.LabBase, LabKey: o.LabKey, SingleController: true}})
	t.Cleanup(b.close)
	if err := b.prepare(context.Background(), func(CampaignEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return b, m
}

func TestRegistryTerminalReplayDoesNotRequireCConvergence(t *testing.T) {
	for _, mode := range []string{"", "registry_runtime_changed", "registry_terminal_changed", "registry_duplicate_history", "registry_intent_changed", "registry_wrong_ack"} {
		t.Run(mode, func(t *testing.T) {
			b, m := regressionRuntime(t, mode)
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			a, tag, e := b.live.create(ctx, m.g.RunID+"-registry", m.g.FixtureA, false)
			if e != nil {
				t.Fatal(e)
			}
			image := "fixture/c@" + testDigest("uncached")
			key := "same-terminal-key"
			old := acceptance{ID: deploymentUUID, Application: a.Name, Generation: 2, Status: "accepted"}
			m.mu.Lock()
			pending := m.apps[a.Name]
			pending.DesiredGeneration = 2
			pending.Image = image
			pending.ObservedState = "failed"
			m.apps[a.Name] = pending
			m.keys[key] = old
			m.keyImage[key] = image
			m.history[a.Name] = []historyEntry{{ID: old.ID, Generation: 2, Status: "failed", Image: image}}
			m.mu.Unlock()
			_, record, e := b.deployment(ctx, a.Name, old.ID)
			if e != nil {
				t.Fatal(e)
			}
			current, currentTag, e := b.replayTerminal(ctx, a, old, image, key, tag, record)
			if mode == "" {
				if e != nil || current.ObservedState != "failed" || current.ObservedGeneration != 1 || currentTag != fmt.Sprintf(`"app:%s:2"`, a.ID) || m.snapshots != 2 {
					t.Fatal("terminal replay required successful old C", e)
				}
			} else if e == nil {
				t.Fatal("replay regression accepted", mode)
			}
		})
	}
}

func TestBaselinePendingConvergenceDoesNotBlockReadLane(t *testing.T) {
	b, m := regressionRuntime(t, "")
	a := b.http.apps[0]
	a.mu.Lock()
	a.changed = time.Now()
	name := a.app.Name
	a.mu.Unlock()
	m.mu.Lock()
	app := m.apps[name]
	app.ObservedGeneration = 0
	app.ObservedState = "reconciling"
	m.apps[name] = app
	m.mu.Unlock()
	seen := make(chan struct{})
	var once sync.Once
	b.http.setObserver(func(method, path string, _ []byte, _, _, _ string, _ apiResponse) error {
		if method == "GET" && strings.HasSuffix(path, "/"+name) {
			once.Do(func() { close(seen) })
		}
		return nil
	})
	defer b.http.setObserver(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	baseline := make(chan error, 1)
	go func() {
		_, e := b.baselineFor(ctx, BaselineEarly, func(CampaignEvent) error { return nil })
		baseline <- e
	}()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal("baseline never polled")
	}
	read := make(chan []ControllerRow, 1)
	go func() { read <- b.http.execute(ctx, controllerJob{lane: ReadLane, slot: 1}) }()
	select {
	case rows := <-read:
		if len(rows) != 1 || rows[0].Status != "healthy" {
			t.Fatal("independent pending read refused")
		}
	case <-time.After(time.Second):
		cancel()
		<-baseline
		t.Fatal("read lane held behind convergence poll")
	}
	cancel()
	if e := <-baseline; e == nil {
		t.Fatal("unconverged baseline became success")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.changed.IsZero() {
		t.Fatal("original acknowledgement deadline erased")
	}
}

func TestFullReadCapacityDoesNotShiftSlotsOrWeakenMutationLane(t *testing.T) {
	s := newControllerSchedule(2*time.Minute, nil)
	s.readCapacity = 4
	s.bursts = [][2]time.Duration{{0, time.Minute}}
	var reads []controllerJob
	for n := 0; n < 4; n++ {
		jobs, _ := s.advance(time.Duration(n) * 200 * time.Millisecond)
		for _, j := range jobs {
			if j.lane == ReadLane {
				reads = append(reads, j)
			}
		}
	}
	if len(reads) != 4 || s.readActive != 4 {
		t.Fatal("reads not independently bounded", len(reads))
	}
	_, gaps := s.advance(800 * time.Millisecond)
	found := false
	for _, j := range gaps {
		if j.lane == ReadLane && j.at == 800*time.Millisecond {
			found = true
		}
	}
	if !found {
		t.Fatal("over-capacity read not recorded as gap")
	}
	s.finish(reads[0])
	jobs, _ := s.advance(time.Second)
	found = false
	for _, j := range jobs {
		if j.lane == ReadLane && j.at == time.Second && j.slot == 6 {
			found = true
		}
	}
	if !found {
		t.Fatal("completion shifted immutable read slots")
	}
	s.busy[MutationLane] = true
	_, gaps = s.advance(time.Minute)
	found = false
	for _, j := range gaps {
		if j.lane == MutationLane {
			found = true
		}
	}
	if !found {
		t.Fatal("mutation serialization weakened")
	}
}
