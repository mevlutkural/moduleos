package genesis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const LiveVersion = "genesis-live-cases-v1"

type LiveCaseID string

const (
	RuntimeCase LiveCaseID = "runtime"
	H2Case      LiveCaseID = "h2"
	SSECase     LiveCaseID = "sse"
	CoreCases   LiveCaseID = "core"
)

type LiveCaseOptions struct {
	Guard                        LabGuard
	Expected                     ExpectedBuild
	APIBase, LabBase             string
	APIKey, LabKey               Credential
	Case                         LiveCaseID
	Disposable, SingleController bool
}
type LiveEvent struct {
	Schema       string      `json:"schema"`
	RunID        string      `json:"run_id"`
	Sequence     uint64      `json:"sequence"`
	ElapsedNS    int64       `json:"elapsed_ns"`
	Case         LiveCaseID  `json:"case"`
	Kind         string      `json:"kind"`
	Stage        string      `json:"stage"`
	Application  string      `json:"application,omitempty"`
	Verdict      Verdict     `json:"verdict"`
	Reason       string      `json:"reason"`
	HTTP         int         `json:"http"`
	Generation   int64       `json:"generation"`
	AppID        string      `json:"app_id,omitempty"`
	DeploymentID string      `json:"deployment_id,omitempty"`
	Lab          *LabReceipt `json:"lab,omitempty"`
}
type LiveCaseResult struct {
	Schema          string    `json:"schema"`
	RunID           string    `json:"run_id"`
	Qualification   Outcome   `json:"qualification"`
	End             string    `json:"end"`
	Checks          []CheckID `json:"checks"`
	ElapsedNS       int64     `json:"elapsed_ns"`
	Events          uint64    `json:"events"`
	RecordedFailure bool      `json:"recorded_failure"`
}
type liveFailure struct {
	verdict Verdict
	reason  string
}

func (e *liveFailure) Error() string  { return "live_case_" + e.reason }
func liveFail(reason string) error    { return &liveFailure{Fail, reason} }
func liveInvalid(reason string) error { return &liveFailure{Invalid, reason} }

type liveCases struct {
	o                   LiveCaseOptions
	http                *httpController
	lab                 *LabClient
	output              io.Writer
	start               time.Time
	sequence            uint64
	caseID              LiveCaseID
	projectID           string
	projectSlug         string
	marker              replayApp
	markerTag, seedHash string
	control             LabObservation
	checks              []CheckID
	owned               map[string]replayApp
	projects            map[string]string
	uncertain           bool
	foreignPrepared     bool
	markerPrepared      bool
	observeStream       func(SSEProof) error
}

func RunLiveCases(parent context.Context, o LiveCaseOptions, output io.Writer) (result LiveCaseResult) {
	result = LiveCaseResult{Schema: LiveVersion, Qualification: NotQualified, End: "configuration_invalid", Checks: []CheckID{}}
	if parent == nil || output == nil || !o.Disposable || !o.SingleController || !o.Guard.validate() || o.Expected.Commit != o.Guard.Source || len(o.APIKey.value) < 32 || len(o.LabKey.value) < 32 || o.APIKey.value == o.LabKey.value || (o.Case != RuntimeCase && o.Case != H2Case && o.Case != SSECase && o.Case != CoreCases) {
		return
	}
	api, _, err := (ObserverOptions{BaseURL: o.APIBase, TargetPlatform: o.Guard.Platform, Expected: o.Expected, Duration: time.Second, Interval: time.Second, RequestTimeout: 5 * time.Second}).validate()
	if err != nil {
		return
	}
	o.APIBase = api
	lab, err := NewLabClient(o.LabBase, o.Guard.RunID, o.LabKey)
	if err != nil {
		return
	}
	defer lab.Close()
	http := newHTTPController(ControllerOptions{BaseURL: api, Credential: o.APIKey, RequestTimeout: 5 * time.Second, FixtureImage: o.Guard.FixtureA, Expected: o.Expected, TargetPlatform: o.Guard.Platform})
	defer http.close()
	c := &liveCases{o: o, http: http, lab: lab, output: output, start: time.Now(), checks: []CheckID{}}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	result.RunID = o.Guard.RunID
	err = c.bootstrap(ctx)
	if err == nil {
		c.caseID = RuntimeCase
		err = c.runtimeCase(ctx)
	}
	if err == nil && (o.Case == H2Case || o.Case == CoreCases) {
		c.caseID = H2Case
		err = c.h2(ctx)
	}
	if err == nil && (o.Case == SSECase || o.Case == CoreCases) {
		c.caseID = SSECase
		err = c.sse(ctx)
	}
	result.End = "completed_subset"
	result.Checks = c.checks
	if err == nil {
		err = c.event("finished", Pass, "ok", 0, replayApp{}, "", nil)
	}
	if err != nil {
		result.End = "invalid"
		var failure *liveFailure
		if errors.As(err, &failure) && failure.verdict == Fail {
			result.End = "failed"
			result.RecordedFailure = true
		}
		reason := "collector"
		verdict := Invalid
		if failure != nil {
			reason, verdict = failure.reason, failure.verdict
		}
		_ = c.event("finished", verdict, reason, 0, replayApp{}, "", nil)
	}
	result.ElapsedNS = int64(time.Since(c.start))
	result.Events = c.sequence
	return
}

func (c *liveCases) event(stage string, verdict Verdict, reason string, http int, a replayApp, deployment string, lab *LabReceipt) error {
	allowed := map[string]bool{"bootstrap": true, "runtime": true, "marker_seed": true, "cas_race": true, "stale_etag": true, "deploy_a": true, "deploy_b": true, "replay": true, "conflicting_key": true, "marker_rollout": true, "rollback": true, "marker_rollback": true, "finalization": true, "wrong_incarnation": true, "foreign_preserved": true, "foreign_removed": true, "sse_app_limit": true, "sse_global_limit": true, "sse_reuse": true, "finished": true}
	allowed["marker_after_reboot"] = true
	if !allowed[stage] || !verdictValidLive(verdict) || !liveReason(reason) || http < 0 || http > 599 {
		return liveInvalid("collector")
	}
	if a.ID != "" && !uuidText.MatchString(a.ID) {
		a = replayApp{}
	}
	if deployment != "" && !uuidText.MatchString(deployment) {
		deployment = ""
	}
	if lab != nil && (!validLabObservation(lab.Observation) || !labReason(lab.Reason)) {
		return liveInvalid("collector")
	}
	c.sequence++
	row := LiveEvent{Schema: LiveVersion, RunID: c.o.Guard.RunID, Sequence: c.sequence, ElapsedNS: int64(time.Since(c.start)), Case: c.caseID, Kind: "assertion", Stage: stage, Verdict: verdict, Reason: reason, HTTP: http, Generation: max(a.DesiredGeneration, 0), AppID: a.ID, DeploymentID: deployment, Lab: lab}
	if json.NewEncoder(c.output).Encode(row) != nil {
		return liveInvalid("collector")
	}
	return nil
}
func (c *liveCases) intent(name string) error {
	if !strings.HasPrefix(name, c.o.Guard.RunID+"-") || len(name) > 63 {
		return liveInvalid("scope")
	}
	c.sequence++
	row := LiveEvent{Schema: LiveVersion, RunID: c.o.Guard.RunID, Sequence: c.sequence, ElapsedNS: int64(time.Since(c.start)), Case: c.caseID, Kind: "intent", Stage: "fixture_intent", Application: name, Reason: "ok"}
	if json.NewEncoder(c.output).Encode(row) != nil {
		return liveInvalid("collector")
	}
	return nil
}

// created records the identity from a verified create response. An intent alone
// shows what the run was about to create, never that it did.
func (c *liveCases) created(name, id string) error {
	c.sequence++
	row := LiveEvent{Schema: LiveVersion, RunID: c.o.Guard.RunID, Sequence: c.sequence, ElapsedNS: int64(time.Since(c.start)), Case: c.caseID, Kind: "created", Stage: "fixture_created", Application: name, AppID: id, Reason: "ok"}
	if json.NewEncoder(c.output).Encode(row) != nil {
		return liveInvalid("collector")
	}
	return nil
}

func verdictValidLive(v Verdict) bool { return v == Pass || v == Fail || v == Invalid }
func liveReason(r string) bool {
	switch r {
	case "ok", "collector", "api_status", "api_identity", "generation", "runtime_identity", "marker", "effect_count", "sse_limit", "sse_slot", "timeout", "scope":
		return true
	}
	return false
}

func (c *liveCases) labDo(ctx context.Context, req LabRequest) (LabReceipt, error) {
	r, err := c.lab.Do(ctx, req)
	if err != nil {
		return r, liveLabFailure(r)
	}
	o := r.Observation
	g := c.o.Guard
	if o.Platform != g.Platform || o.Engine != hashLab([]byte(g.EngineID)) || o.Source != g.Source || o.CandidateManifest != imageDigest(g.CandidateReference) || o.ControlImage != g.CandidateConfig || o.ControlProcess == "" || o.Boot == "" || o.SSEGlobal != g.SSEGlobal || o.SSEPerApp != g.SSEPerApp {
		return r, liveFail("runtime_identity")
	}
	if c.control.ControlProcess != "" && (o.ControlProcess != c.control.ControlProcess || o.ControlTask != c.control.ControlTask || o.ControlContainer != c.control.ControlContainer || o.Boot != c.control.Boot) {
		return r, liveFail("runtime_identity")
	}
	return r, nil
}

func liveLabFailure(r LabReceipt) error {
	switch r.Reason {
	case "owner_mismatch", "fixture_mismatch":
		return liveFail("runtime_identity")
	case "marker_mismatch":
		return liveFail("marker")
	}
	return liveInvalid("collector")
}

func (c *liveCases) bootstrap(ctx context.Context) error {
	c.caseID = RuntimeCase
	// API build identity is observed independently before API credentials are used.
	for _, probe := range []ProbeID{VersionProbe, LiveProbe, ReadyProbe} {
		r, err := c.http.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", false)
		if err != nil {
			return liveInvalid("collector")
		}
		if validateProbe(probe, r.code, "application/json", "", r.body, c.o.Expected) != Healthy {
			return liveInvalid("scope")
		}
	}
	identity, err := c.labDo(ctx, LabRequest{Action: LabIdentity})
	if err != nil {
		return err
	}
	c.control = identity.Observation
	project := c.o.Guard.RunID + "-p0"
	r, err := c.http.call(ctx, "GET", "/api/v1/projects/"+project, nil, "", true)
	if err != nil || r.code != 404 {
		return liveInvalid("scope")
	}
	if err = c.intent(project); err != nil {
		return err
	}
	data, _ := json.Marshal(struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}{project, project})
	r, err = c.http.call(ctx, "POST", "/api/v1/projects", data, "", true)
	var p struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err != nil {
		c.uncertain = true
		return liveInvalid("collector")
	}
	if r.code != 201 || selected(r.body, &p) != nil || !uuidText.MatchString(p.ID) || p.Slug != project {
		c.uncertain = true
		return liveFail("api_identity")
	}
	c.projectID = p.ID
	c.projectSlug = project
	if c.projects == nil {
		c.projects = map[string]string{}
	}
	c.projects[project] = p.ID
	if err = c.created(project, p.ID); err != nil {
		return err
	}
	return c.event("bootstrap", Pass, "ok", 201, replayApp{}, "", &identity)
}

func (c *liveCases) create(ctx context.Context, name, image string, marker bool) (replayApp, string, error) {
	r, err := c.http.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
	if err != nil || r.code != 404 {
		return replayApp{}, "", liveInvalid("scope")
	}
	if err = c.intent(name); err != nil {
		return replayApp{}, "", err
	}
	body := struct {
		Name     string            `json:"name"`
		Project  string            `json:"project_slug"`
		Image    string            `json:"image"`
		Replicas int               `json:"replicas"`
		Expose   bool              `json:"expose"`
		Env      map[string]string `json:"env_vars"`
		Volumes  []struct {
			Source   string `json:"source"`
			Target   string `json:"target"`
			ReadOnly bool   `json:"read_only"`
		} `json:"volumes,omitempty"`
	}{Name: name, Project: c.projectSlug, Image: image, Replicas: 1, Env: map[string]string{"OPS_MARKER": c.o.Guard.RunID, "OPS_CRASH": "0", "GENESIS_RUN_ID": c.o.Guard.RunID}}
	if marker {
		body.Volumes = append(body.Volumes, struct {
			Source   string `json:"source"`
			Target   string `json:"target"`
			ReadOnly bool   `json:"read_only"`
		}{filepath.Join(c.o.Guard.AppRoot, c.o.Guard.RunID, "marker"), "/data", false})
	}
	data, _ := json.Marshal(body)
	r, err = c.http.call(ctx, "POST", "/api/v1/apps", data, "", true)
	var a replayApp
	if err != nil {
		c.uncertain = true
		return a, "", liveInvalid("collector")
	}
	if r.code != 201 || selected(r.body, &a) != nil || !uuidText.MatchString(a.ID) || a.Name != name || a.ProjectID != c.projectID || a.DesiredGeneration != 1 || a.Replicas != 1 || imageDigest(a.Image) != imageDigest(image) {
		c.uncertain = true
		return a, "", liveFail("api_identity")
	}
	tag := fmt.Sprintf(`"app:%s:1"`, a.ID)
	if c.owned == nil {
		c.owned = map[string]replayApp{}
	}
	c.owned[name] = a
	if err = c.created(name, a.ID); err != nil {
		return a, "", err
	}
	if len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != tag {
		return a, "", liveFail("api_identity")
	}
	return a, tag, nil
}

func (c *liveCases) wait(ctx context.Context, budget time.Duration, probe func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		if ctx.Err() != nil {
			return liveInvalid("timeout")
		}
		ok, err := probe(ctx)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return liveInvalid("timeout")
		}
		if ok {
			return nil
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return liveInvalid("timeout")
		case <-timer.C:
		}
	}
}
func (c *liveCases) converged(ctx context.Context, a replayApp, image string) (replayApp, LabReceipt, error) {
	var current replayApp
	var proof LabReceipt
	err := c.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
		var err error
		current, _, err = c.http.app(ctx, a.Name)
		if err != nil {
			return false, liveInvalid("collector")
		}
		if current.ID != a.ID || current.ProjectID != c.projectID || current.Name != a.Name || current.DesiredGeneration != a.DesiredGeneration || current.Replicas != a.Replicas || imageDigest(current.Image) != imageDigest(image) {
			return false, liveFail("api_identity")
		}
		if current.ObservedGeneration != current.DesiredGeneration || current.ObservedState != "running" || imageDigest(current.ObservedImage) != imageDigest(image) {
			return false, nil
		}
		kind := fixtureKind(c.o.Guard, image)
		if kind == "" {
			return false, liveInvalid("scope")
		}
		proof, err = c.lab.Do(ctx, LabRequest{Action: LabApplication, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: a.Replicas, Image: kind})
		if err != nil {
			if proof.Reason == "not_converged" || proof.Reason == "resource_missing" {
				return false, nil
			}
			return false, liveLabFailure(proof)
		}
		if err = c.checkControl(proof); err != nil {
			return false, err
		}
		if proof.Observation.Generation != a.DesiredGeneration || proof.Observation.Desired != a.Replicas || proof.Observation.Running != a.Replicas {
			return false, liveFail("runtime_identity")
		}
		o := proof.Observation
		config := c.o.Guard.FixtureConfigA
		if imageDigest(image) == imageDigest(c.o.Guard.FixtureB) {
			config = c.o.Guard.FixtureConfigB
		}
		if kind == "c" {
			config = c.o.Guard.Faults.UncachedConfig
		}
		if o.Service == "" || o.Task == "" || o.Spec == "" || o.Image != config || (a.Replicas == 1 && o.Container == "") {
			return false, liveFail("runtime_identity")
		}
		return true, nil
	})
	return current, proof, err
}
func (c *liveCases) checkControl(r LabReceipt) error {
	o := r.Observation
	if o.Configuration != c.control.Configuration {
		return liveFail("runtime_identity")
	}
	g := c.o.Guard
	if o.Platform != g.Platform || o.Engine != c.control.Engine || o.Source != g.Source || o.CandidateManifest != imageDigest(g.CandidateReference) || o.ControlImage != g.CandidateConfig || o.ControlProcess != c.control.ControlProcess || o.ControlTask != c.control.ControlTask || o.ControlContainer != c.control.ControlContainer || o.Boot != c.control.Boot || o.SSEGlobal != g.SSEGlobal || o.SSEPerApp != g.SSEPerApp {
		return liveFail("runtime_identity")
	}
	return nil
}

func (c *liveCases) runtimeCase(ctx context.Context) error {
	c.markerPrepared = true
	prepared, err := c.labDo(ctx, LabRequest{Action: LabPrepareMarker})
	if err != nil {
		return err
	}
	if prepared.Observation.Mount != hashLab([]byte(filepath.Join(c.o.Guard.AppRoot, c.o.Guard.RunID, "marker"))) {
		return liveFail("scope")
	}
	a, tag, err := c.create(ctx, c.o.Guard.RunID+"-marker", c.o.Guard.FixtureA, true)
	if err != nil {
		return err
	}
	c.marker, c.markerTag = a, tag
	a, proof, err := c.converged(ctx, a, c.o.Guard.FixtureA)
	if err != nil {
		return err
	}
	c.marker, c.markerTag = a, tag
	if err = c.event("runtime", Pass, "ok", 200, a, "", &proof); err != nil {
		return err
	}
	seed, err := c.labDo(ctx, LabRequest{Action: LabMarkerSeed, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: 1, Image: "a"})
	if err != nil {
		return err
	}
	if seed.Observation.Mount != prepared.Observation.Mount || seed.Observation.Marker != hashLab(markerContent(c.o.Guard.RunID)) || seed.Observation.MarkerBytes != len(markerContent(c.o.Guard.RunID)) {
		return liveFail("marker")
	}
	c.seedHash = seed.Observation.Marker
	c.checks = append(c.checks, MarkerFlushed)
	return c.event("marker_seed", Pass, "ok", 200, a, "", &seed)
}

func (c *liveCases) delete(ctx context.Context, a replayApp) error {
	current, tag, err := c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if current.ID != a.ID {
		return liveFail("api_identity")
	}
	r, err := c.http.call(ctx, "DELETE", "/api/v1/apps/"+a.Name, nil, tag, true)
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 202 {
		return liveFail("api_status")
	}
	return c.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
		r, err := c.http.call(ctx, "GET", "/api/v1/apps/"+a.Name, nil, "", true)
		if err != nil {
			return false, liveInvalid("collector")
		}
		if r.code != 404 {
			return false, nil
		}
		proof, err := c.lab.Do(ctx, LabRequest{Action: LabAbsent, Application: a.Name, AppID: a.ID, Generation: current.DesiredGeneration, Replicas: current.Replicas, Image: "a"})
		if err != nil && proof.Reason == "resource_missing" {
			proof, err = c.lab.Do(ctx, LabRequest{Action: LabNoRuntime, Application: a.Name, AppID: a.ID, Generation: current.DesiredGeneration, Replicas: current.Replicas, Image: "a"})
		}
		if err != nil {
			if proof.Reason == "not_converged" {
				return false, nil
			}
			return false, liveInvalid("collector")
		}
		if c.checkControl(proof) != nil || !proof.Observation.Absent {
			return false, liveFail("runtime_identity")
		}
		delete(c.owned, a.Name)
		return true, c.event("finalization", Pass, "ok", 404, a, "", &proof)
	})
}

func (c *liveCases) h2(ctx context.Context) error {
	a, originalTag, err := c.create(ctx, c.o.Guard.RunID+"-h2", c.o.Guard.FixtureA, false)
	if err != nil {
		return err
	}
	originalID := a.ID
	if _, _, err = c.converged(ctx, a, c.o.Guard.FixtureA); err != nil {
		return err
	}
	type attempt struct {
		response apiResponse
		err      error
	}
	results := make(chan attempt, 2)
	patch, _ := json.Marshal(map[string]any{"env_vars": map[string]string{"OPS_MARKER": c.o.Guard.RunID, "OPS_CRASH": "0", "GENESIS_RUN_ID": c.o.Guard.RunID, "GENESIS_SETTING": "changed"}})
	var wg sync.WaitGroup
	wg.Add(2)
	for _, request := range []struct {
		method, path string
		body         []byte
	}{{"POST", "/api/v1/apps/" + a.Name + "/scale", []byte(`{"replicas":2}`)}, {"PATCH", "/api/v1/apps/" + a.Name, patch}} {
		go func(r struct {
			method, path string
			body         []byte
		}) {
			defer wg.Done()
			response, err := c.http.call(ctx, r.method, r.path, r.body, originalTag, true)
			results <- attempt{response, err}
		}(request)
	}
	wg.Wait()
	close(results)
	accepted, rejected := 0, 0
	for result := range results {
		if result.err != nil {
			return liveInvalid("collector")
		}
		if result.response.code == 202 {
			accepted++
		} else if result.response.code == 412 {
			rejected++
		} else {
			return liveFail("api_status")
		}
	}
	if accepted != 1 || rejected != 1 {
		return liveFail("effect_count")
	}
	a, _, err = c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if a.ID != originalID || a.ProjectID != c.projectID || a.DesiredGeneration != 2 {
		return liveFail("generation")
	}
	if err = c.event("cas_race", Pass, "ok", 202, a, "", nil); err != nil {
		return err
	}
	before := a.DesiredGeneration
	r, err := c.http.call(ctx, "POST", "/api/v1/apps/"+a.Name+"/scale", []byte(`{"replicas":1}`), originalTag, true)
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 412 {
		return liveFail("api_status")
	}
	current, tag, err := c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if current.ID != a.ID || current.DesiredGeneration != before {
		return liveFail("generation")
	}
	if err = c.event("stale_etag", Pass, "ok", 412, current, "", nil); err != nil {
		return err
	}
	if current.Replicas != 1 {
		expected := current.DesiredGeneration + 1
		r, err = c.http.call(ctx, "POST", "/api/v1/apps/"+a.Name+"/scale", []byte(`{"replicas":1}`), tag, true)
		if err != nil || r.code != 202 {
			return liveInvalid("collector")
		}
		current, _, err = c.http.app(ctx, a.Name)
		if err != nil {
			return liveInvalid("collector")
		}
		if current.ID != originalID || current.DesiredGeneration != expected || current.Replicas != 1 {
			return liveFail("generation")
		}
	}
	if _, _, err = c.converged(ctx, current, c.o.Guard.FixtureA); err != nil {
		return err
	}
	if err = c.deployAndRollback(ctx); err != nil {
		return err
	}
	if err = c.delete(ctx, current); err != nil {
		return err
	}
	fresh, tag, err := c.create(ctx, a.Name, c.o.Guard.FixtureA, false)
	if err != nil {
		return err
	}
	if fresh.ID == a.ID || fresh.DesiredGeneration != 1 {
		return liveFail("api_identity")
	}
	if _, _, err = c.converged(ctx, fresh, c.o.Guard.FixtureA); err != nil {
		return err
	}
	r, err = c.http.call(ctx, "POST", "/api/v1/apps/"+fresh.Name+"/scale", []byte(`{"replicas":1}`), originalTag, true)
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 412 {
		return liveFail("api_status")
	}
	check, newTag, err := c.http.app(ctx, fresh.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if check.ID != fresh.ID || check.DesiredGeneration != 1 || tag != newTag {
		return liveFail("generation")
	}
	if err = c.event("wrong_incarnation", Pass, "ok", 412, check, "", nil); err != nil {
		return err
	}
	if err = c.delete(ctx, fresh); err != nil {
		return err
	}
	if err = c.foreignCase(ctx); err != nil {
		return err
	}
	c.checks = append(c.checks, "mutation_ownership_finalization")
	return nil
}
