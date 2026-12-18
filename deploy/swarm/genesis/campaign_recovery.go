package genesis

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"time"
)

// RecoveryVersion identifies the result of removing what a dead controller
// left behind. It is never evidence and never qualifies or repairs a run.
const RecoveryVersion = "genesis-recovery-v1"

const recoveryRunBudget = 25 * time.Minute

// recoverySettle lets the control plane finish a create request that the dead
// controller sent last. Until then a 404 does not prove that nothing was created.
const recoverySettle = time.Minute

type RecoveryOptions struct {
	Guard             LabGuard
	Expected          ExpectedBuild
	APIBase, LabBase  string
	APIKey, RotateKey Credential
	LabKey            Credential
	// Evidence holds the exclusive lock of the original transcript, so no live
	// controller writes to the API during the recovery.
	Evidence *RecoveryEvidence
	settle   time.Duration
}

type RecoveryResult struct {
	Schema        string   `json:"schema"`
	RunID         string   `json:"run_id"`
	Qualification Outcome  `json:"qualification"`
	End           string   `json:"end"`
	Applications  int      `json:"applications_absent"`
	Projects      int      `json:"projects_absent"`
	Unresolved    []string `json:"unresolved"` // resource names or fixed labels, never raw errors
}

type recoveryApp struct{ ids map[string]bool }

// recoveryLedger is the ownership a run recorded durably. An intent names what
// the run was about to create. Only the identity from a create response proves
// that an existing resource is the run's own.
type recoveryLedger struct {
	apps     map[string]*recoveryApp
	projects []recoveryOwnedProject
	leases   map[ScenarioID]string
	cleaned  bool
}

type recoveryOwnedProject struct{ slug, id string }

// readRecoveryLedger accepts the durable prefix of an interrupted transcript.
// A torn last line is expected after a crash; anything else out of sequence is
// refused, because deletion must not act on an edited ownership record.
func readRecoveryLedger(input io.Reader, g LabGuard, key Credential) (*recoveryLedger, error) {
	refused := errors.New("recovery_evidence_invalid")
	if input == nil || !g.validate() {
		return nil, refused
	}
	l := &recoveryLedger{apps: map[string]*recoveryApp{}, leases: map[ScenarioID]string{}}
	project := map[string]int{}
	remember := func(name, id string) {
		if a := l.apps[name]; a != nil && uuidText.MatchString(id) {
			a.ids[id] = true
		}
	}
	scan := bufio.NewScanner(io.LimitReader(input, MaxCampaignEvidence+1))
	scan.Buffer(make([]byte, 4096), 65536)
	scan.Split(campaignPrefixLine)
	var sequence uint64
	var previous string
	for scan.Scan() {
		line := scan.Bytes()
		var e CampaignEvent
		if !authenticEvidence(key, line) || decodeLab(line, &e) != nil || !validCampaignEvent(e, g.RunID) || e.Schema != CampaignVersion || e.RunID != g.RunID || e.Sequence != sequence+1 || e.Previous != previous {
			return nil, refused
		}
		sequence, previous = e.Sequence, hashLab(line)
		if e.Manifest != nil && (e.Manifest.Scope != nativeScope(g) || e.Manifest.Source != g.Source) {
			return nil, refused
		}
		if v := e.Live; v != nil && v.Kind == "intent" {
			if recoveryProject(g.RunID, v.Application) {
				if _, known := project[v.Application]; !known {
					project[v.Application] = len(l.projects)
					l.projects = append(l.projects, recoveryOwnedProject{slug: v.Application})
				}
			} else {
				// A repeated intent follows a verified 404: a new incarnation.
				l.apps[v.Application] = &recoveryApp{ids: map[string]bool{}}
			}
		}
		if v := e.Live; v != nil && v.Kind == "created" {
			if i, known := project[v.Application]; known {
				l.projects[i].id = v.AppID
			} else {
				remember(v.Application, v.AppID)
			}
		}
		// The replay case creates its application outside the live cases. A read
		// is not a proof: it also answers for an application of someone else.
		if p := e.API; p != nil && p.Action == "create" && p.HTTP == 201 && p.App != nil {
			remember(p.Name, p.App.ID)
		}
		natives := []*NativeReceipt{e.Native}
		if e.Fault != nil {
			natives = append(natives, e.Fault.Native)
		}
		for _, n := range natives {
			if n != nil && nativeScenario(n.Scenario) && digest.MatchString(n.Lease) {
				if n.Stage == "committed" {
					// Later cases may change the same service again. A finished
					// case has nothing to reverse and must not be compared.
					delete(l.leases, n.Scenario)
				} else {
					l.leases[n.Scenario] = n.Lease
				}
			}
		}
		l.cleaned = l.cleaned || e.Type == "cleanup_finished"
	}
	if scan.Err() != nil || sequence == 0 {
		return nil, refused
	}
	return l, nil
}

func recoveryProject(run, name string) bool {
	n, ok := strings.CutPrefix(name, run+"-p")
	return ok && len(n) == 1 && n >= "0" && n <= "9"
}

// RecoverCampaign reverses any recorded native fault and removes only resources
// the interrupted run recorded as its own. It first takes the agent's writer
// lease for cleanup only, so a controller that is still alive fails instead of
// continuing beside it. It may be repeated.
func RecoverCampaign(parent context.Context, o RecoveryOptions) (r RecoveryResult) {
	r = RecoveryResult{Schema: RecoveryVersion, RunID: o.Guard.RunID, Qualification: NotQualified, End: "configuration_invalid", Unresolved: []string{}}
	if parent == nil || o.Evidence == nil || o.Evidence.EvidenceID() == "" || !o.Guard.validate() || o.Guard.Faults == nil || o.Expected.Commit != o.Guard.Source || len(o.APIKey.value) < 32 || len(o.LabKey.value) < 32 || o.APIKey.value == o.LabKey.value {
		return
	}
	api, _, err := (ObserverOptions{BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Duration: time.Second, Interval: time.Second, RequestTimeout: 5 * time.Second}).validate()
	if err != nil {
		return
	}
	o.APIBase, o.settle = api, recoverySettle
	if _, err = o.Evidence.f.Seek(0, io.SeekStart); err != nil {
		r.End = "recovery_evidence_invalid"
		return
	}
	ledger, err := readRecoveryLedger(o.Evidence.f, o.Guard, transcriptKey(o.LabKey, o.Evidence))
	if err != nil {
		r.End = err.Error()
		return
	}
	if ledger.cleaned {
		r.End = "already_clean"
		return
	}
	ctx, cancel := context.WithTimeout(parent, recoveryRunBudget)
	defer cancel()
	lab, err := NewLabClient(o.LabBase, o.Guard.RunID, o.LabKey)
	if err != nil {
		r.End = "configuration_invalid"
		return
	}
	defer lab.Close()
	lab.readContinuity = true
	lab.expectedAgentPublic = o.Guard.Faults.AgentPublic
	native, err := newNativeClient(o.LabBase, o.Guard, o.LabKey)
	if err != nil {
		r.End = "configuration_invalid"
		return
	}
	defer native.close()
	recoverOwned(ctx, o, ledger, lab, func(id ScenarioID, lease string) bool {
		return recoveryReversed(ctx, native, id, lease)
	}, &r)
	return
}

func recoverOwned(ctx context.Context, o RecoveryOptions, ledger *recoveryLedger, lab *LabClient, reversed func(ScenarioID, string) bool, r *RecoveryResult) {
	unresolved := func(name string) { r.Unresolved = append(r.Unresolved, name) }
	r.End = "incomplete"
	settled := time.Now().Add(o.settle)
	// The takeover is recorded even when the control plane is still down; only
	// a refused or unanswered lease stops here, before any mutation.
	if receipt, e := lab.Do(ctx, LabRequest{Action: LabRecover}); e != nil && (receipt.Schema == "" || recoveryLeaseRefused(receipt.Reason)) {
		unresolved("agent_lease")
		return
	}
	for _, req := range requirements {
		lease := ledger.leases[req.id]
		if lease == "" {
			continue
		}
		if !reversed(req.id, lease) {
			unresolved("fault:" + string(req.id))
		}
	}
	if len(r.Unresolved) != 0 {
		// Deleting through a control plane with an open fault is not safe.
		return
	}

	http := newHTTPController(ControllerOptions{BaseURL: o.APIBase, Credential: o.APIKey, RequestTimeout: 5 * time.Second, FixtureImage: o.Guard.FixtureA, Expected: o.Expected, TargetPlatform: o.Guard.Platform})
	defer http.close()
	c := &liveCases{o: LiveCaseOptions{Guard: o.Guard, Expected: o.Expected}, http: http, lab: lab, output: io.Discard, start: time.Now(), owned: map[string]replayApp{}}
	if !recoveryReady(ctx, c, o) {
		unresolved("control_plane")
		return
	}
	if c.wait(ctx, 2*time.Minute, func(ctx context.Context) (bool, error) {
		v, e := lab.Do(ctx, LabRequest{Action: LabForeignRemove, Application: o.Guard.RunID + "-foreign"})
		if e != nil {
			if v.Reason == "not_converged" {
				return false, nil
			}
			return false, e
		}
		return v.Observation.Absent, nil
	}) != nil {
		unresolved("foreign_service")
	}
	names := make([]string, 0, len(ledger.apps))
	for name := range ledger.apps {
		names = append(names, name)
	}
	sort.Strings(names)
	markerID, markerGone := "00000000-0000-0000-0000-000000000000", true
	for _, name := range names {
		if name == o.Guard.RunID+"-marker" {
			for id := range ledger.apps[name].ids {
				markerID = id
			}
		}
		if recoverApp(ctx, c, name, ledger.apps[name], settled) {
			r.Applications++
		} else {
			unresolved(name)
			markerGone = markerGone && name != o.Guard.RunID+"-marker"
		}
	}
	// The agent's own ledger proves ownership of the marker directory, also
	// when the controller died before its application existed. An application
	// that may still exist keeps its directory, even with no task running yet.
	if !markerGone {
		unresolved("marker_directory")
	} else if v, e := lab.Do(ctx, LabRequest{Action: LabMarkerCleanup, Application: o.Guard.RunID + "-marker", AppID: markerID, Generation: 1, Replicas: 1, Image: "a"}); e != nil || !v.Observation.Absent {
		unresolved("marker_directory")
	}
	for _, p := range ledger.projects {
		if recoverProject(ctx, c, p, settled) {
			r.Projects++
		} else {
			unresolved(p.slug)
		}
	}
	if len(r.Unresolved) == 0 {
		r.End = "recovered"
	}
}

func recoveryLeaseRefused(reason string) bool {
	switch reason {
	case "scope_invalid", "sequence_invalid", "lease_conflict", "journal_invalid":
		return true
	}
	return false
}

// recoveryReversed is idempotent in the agent. Reversal may restart the Engine
// or the control plane, so a transient refusal is retried within its budget.
func recoveryReversed(ctx context.Context, native *nativeClient, id ScenarioID, lease string) bool {
	ctx, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	for ctx.Err() == nil {
		v, e := native.call(ctx, NativeReverse, id, lease, nil)
		// Swarm or Docker may accept the reversal of these dependencies long
		// before they work again, and no later check uses them.
		settled := v.Restored || id != IngressLoss && id != RegistryFailure
		if e == nil && (v.Stage == "restored" && settled || v.Stage == "committed") {
			return true
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return false
}

// recoveryReady waits for the reversed control plane and finds which of the two
// run credentials it accepts; the run may have died on either side of rotation.
func recoveryReady(ctx context.Context, c *liveCases, o RecoveryOptions) bool {
	return c.wait(ctx, 5*time.Minute, func(ctx context.Context) (bool, error) {
		for _, probe := range []ProbeID{VersionProbe, LiveProbe, ReadyProbe} {
			v, e := c.http.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", false)
			if e != nil || validateProbe(probe, v.code, "application/json", "", v.body, c.o.Expected) != Healthy {
				return false, nil
			}
		}
		for _, key := range []Credential{o.APIKey, o.RotateKey} {
			if len(key.value) < 32 {
				continue
			}
			c.http.setCredential(key)
			v, e := c.http.call(ctx, "GET", "/api/v1/projects/"+c.o.Guard.RunID+"-p0", nil, "", true)
			if e != nil {
				return false, nil
			}
			if v.code == 401 {
				continue
			}
			if v.code != 200 && v.code != 404 {
				return false, nil
			}
			identity, e := c.labDo(ctx, LabRequest{Action: LabIdentity})
			if e != nil {
				return false, nil
			}
			c.control = identity.Observation
			return true, nil
		}
		return false, nil
	}) == nil
}

// recoveryNeverCreated resolves an intent without a recorded response. Anything
// that appears under the name is not proven to be the run's own.
func recoveryNeverCreated(ctx context.Context, c *liveCases, path string, settled time.Time) bool {
	return c.wait(ctx, 2*recoverySettle, func(ctx context.Context) (bool, error) {
		late := time.Now().After(settled)
		v, e := c.http.call(ctx, "GET", path, nil, "", true)
		if e != nil || v.code != 404 {
			return false, errors.New("recovery_unproven")
		}
		return late, nil
	}) == nil
}

func recoverApp(ctx context.Context, c *liveCases, name string, owned *recoveryApp, settled time.Time) bool {
	if len(owned.ids) == 0 {
		return recoveryNeverCreated(ctx, c, "/api/v1/apps/"+name, settled)
	}
	v, e := c.http.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
	if e != nil {
		return false
	}
	if v.code == 404 {
		for id := range owned.ids {
			if !recoveryAbsent(ctx, c, name, id) {
				return false
			}
		}
		return true
	}
	a, _, e := c.http.app(ctx, name)
	if e != nil || a.Name != name || !uuidText.MatchString(a.ID) || !owned.ids[a.ID] {
		return false
	}
	return c.delete(ctx, a) == nil
}

func recoveryAbsent(ctx context.Context, c *liveCases, name, id string) bool {
	return c.wait(ctx, 2*time.Minute, func(ctx context.Context) (bool, error) {
		req := LabRequest{Action: LabAbsent, Application: name, AppID: id, Generation: 1, Image: "a"}
		v, e := c.lab.Do(ctx, req)
		if e != nil && v.Reason == "resource_missing" {
			req.Action = LabNoRuntime
			v, e = c.lab.Do(ctx, req)
		}
		if e != nil {
			if v.Reason == "not_converged" {
				return false, nil
			}
			return false, e
		}
		return v.Observation.Absent, nil
	}) == nil
}

// recoverProject checks the UUID and then deletes by slug, because the API has no
// conditional project deletion. Nothing can replace the project in between: the
// slug contains the random run ID, and only the holder of the transcript lock
// creates or deletes under it. Normal cleanup relies on the same exclusion.
func recoverProject(ctx context.Context, c *liveCases, owned recoveryOwnedProject, settled time.Time) bool {
	path := "/api/v1/projects/" + owned.slug
	if owned.id == "" {
		return recoveryNeverCreated(ctx, c, path, settled)
	}
	v, e := c.http.call(ctx, "GET", path, nil, "", true)
	if e != nil {
		return false
	}
	if v.code == 404 {
		return true
	}
	var p struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if v.code != 200 || selected(v.body, &p) != nil || p.Slug != owned.slug || !uuidText.MatchString(owned.id) || p.ID != owned.id {
		return false
	}
	if v, e = c.http.call(ctx, "DELETE", path, nil, "", true); e != nil || v.code != 202 {
		return false
	}
	return c.wait(ctx, 2*time.Minute, func(ctx context.Context) (bool, error) {
		v, e := c.http.call(ctx, "GET", path, nil, "", true)
		return e == nil && v.code == 404, nil
	}) == nil
}
