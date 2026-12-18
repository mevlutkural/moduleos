package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A protocol model, not runtime evidence. The separate Unix Engine fixture tests
// the actual typed runtime client; a native full rehearsal remains mandatory.
type liveModel struct {
	mu                      sync.Mutex
	g                       LabGuard
	mode                    string
	apps                    map[string]replayApp
	projects                map[string]string
	history                 map[string][]historyEntry
	keys                    map[string]acceptance
	keyImage                map[string]string
	rollback                map[string]string
	streamCount             map[string]int
	streamTotal             int
	next                    int
	seeded, foreign         bool
	deletes, mutations      int
	controlEpoch            int
	streamStop              chan struct{}
	markerPrepared          bool
	foreignReads, snapshots int
}

func (m *liveModel) close() error { return nil }
func (m *liveModel) perform(_ context.Context, r LabRequest) (LabObservation, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := testLabObservation(m.g)
	o.ObservedUTC = time.Now().UTC().Format(time.RFC3339Nano)
	if m.controlEpoch > 0 {
		o.ControlTask = testDigest(fmt.Sprint("task-", m.controlEpoch))
		o.ControlContainer = testDigest(fmt.Sprint("container-", m.controlEpoch))
		o.ControlProcess = testDigest(fmt.Sprint("process-", m.controlEpoch))
	}
	if m.mode == "wrong_process" {
		o.ControlProcess = testDigest("changed-control-process")
	}
	switch r.Action {
	case LabControlKill, LabControlTerm:
		o.ControlSignalUTC = time.Now().UTC().Format(time.RFC3339Nano)
		o.ControlStopped = true
		o.ControlExitKnown = m.mode != "unknown_exit"
		if r.Action == LabControlKill {
			o.ControlExitCode = 137
		}
		if m.mode == "nonzero_exit" {
			o.ControlExitCode = 1
		}
		m.controlEpoch++
		if m.streamStop != nil {
			close(m.streamStop)
		}
		m.streamStop = make(chan struct{})
		o.ControlStoppedUTC = time.Now().UTC().Format(time.RFC3339Nano)
		return o, "ok"
	case LabIdentity, LabRecover:
		return o, "ok"
	case LabResources:
		o.Resources = testCampaignResource()
		return o, "ok"
	case LabPrepareMarker:
		m.markerPrepared = true
		o.Mount = hashLab([]byte(filepath.Join(m.g.AppRoot, m.g.RunID, "marker")))
		return o, "ok"
	case LabForeignCreate:
		m.foreign = true
		if m.mode == "foreign_create_partial" {
			return o, "transport"
		}
		o.Service = testDigest("foreign")
		o.Spec = testDigest("foreign-spec")
		return o, "ok"
	case LabForeignInspect:
		o.Service = testDigest("foreign")
		o.Spec = testDigest("foreign-spec")
		return o, "ok"
	case LabRuntimeSnapshot:
		m.snapshots++
		o.Service = testDigest("terminal-service")
		o.Spec = testDigest("terminal-spec")
		o.Task = testDigest("terminal-task")
		o.Generation = 1
		o.Desired = 1
		o.Running = 1
		o.Image = m.g.FixtureConfigA
		if m.mode == "registry_runtime_changed" && m.snapshots > 1 {
			o.Task = testDigest("new-effect")
		}
		return o, "ok"
	case LabForeignRemove:
		m.foreign = false
		o.Service = testDigest("foreign")
		o.Absent = true
		return o, "ok"
	case LabAbsent:
		_, exists := m.apps[r.Application]
		if exists {
			return o, "not_converged"
		}
		o.Absent = true
		o.Service = testDigest(r.AppID)
		return o, "ok"
	case LabMarkerCleanup:
		if _, exists := m.apps[r.Application]; exists {
			return o, "not_converged"
		}
		o.Absent = true
		m.markerPrepared = false
		return o, "ok"
	}
	a, exists := m.apps[r.Application]
	if !exists {
		return o, "resource_missing"
	}
	if a.ID != r.AppID || a.DesiredGeneration != r.Generation || a.Replicas != r.Replicas {
		return o, "owner_mismatch"
	}
	if m.mode == "marker_not_converged" && r.Action == LabApplication && r.Application == m.g.RunID+"-marker" {
		return o, "not_converged"
	}
	o.Service = testDigest(a.ID)
	o.Spec = testDigest(a.ID + "spec")
	o.Task = testDigest(fmt.Sprint(a.ID, a.DesiredGeneration))
	o.Container = testDigest(a.ID + "container")
	o.Generation = a.DesiredGeneration
	o.Desired = a.Replicas
	o.Running = a.Replicas
	o.Image = m.g.FixtureConfigA
	if m.mode == "missing_runtime_proof" {
		o.Service = ""
		o.Task = ""
		o.Spec = ""
		o.Container = ""
	}
	if r.Image == "b" {
		o.Image = m.g.FixtureConfigB
	}
	if r.Action == LabMarkerRead || r.Action == LabMarkerSeed {
		if r.Action == LabMarkerSeed {
			if m.seeded {
				return o, "marker_exists"
			}
			m.seeded = true
		}
		if !m.seeded {
			return o, "marker_absent"
		}
		o.Mount = hashLab([]byte(filepath.Join(m.g.AppRoot, m.g.RunID, "marker")))
		o.Marker = hashLab(markerContent(m.g.RunID))
		o.MarkerBytes = len(markerContent(m.g.RunID))
		if m.mode == "marker_corrupt" {
			o.Marker = testDigest("corrupt")
		}
	}
	return o, "ok"
}
func (m *liveModel) handle(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/v1/apps") && !strings.HasPrefix(r.URL.Path, "/api/v1/projects") {
		healthyHandler(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("k", 64) {
		w.WriteHeader(401)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v1/apps/")
	name, tail, _ := strings.Cut(p, "/")
	if tail == "logs/stream" {
		m.mu.Lock()
		if m.mode != "missing_limits" && (m.streamTotal >= m.g.SSEGlobal || m.streamCount[name] >= m.g.SSEPerApp) {
			m.mu.Unlock()
			w.WriteHeader(429)
			return
		}
		m.streamCount[name]++
		m.streamTotal++
		if m.streamStop == nil {
			m.streamStop = make(chan struct{})
		}
		streamStop := m.streamStop
		m.mu.Unlock()
		defer func() {
			if m.mode == "delayed_release" {
				time.Sleep(30 * time.Millisecond)
			}
			m.mu.Lock()
			m.streamCount[name]--
			m.streamTotal--
			m.mu.Unlock()
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, ": connected\n\nevent: log\ndata: {\"stream\":\"stdout\",\"message\":%q}\n", "ops-"+m.g.RunID+"-a")
		if m.mode != "partial_event" {
			fmt.Fprint(w, "\n")
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-streamStop:
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/api/v1/projects/") {
		slug := strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")
		id, exists := m.projects[slug]
		if !exists {
			w.WriteHeader(404)
			return
		}
		if r.Method == "DELETE" {
			for _, a := range m.apps {
				if a.ProjectID == id {
					w.WriteHeader(409)
					return
				}
			}
			delete(m.projects, slug)
			w.WriteHeader(202)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"slug":%q}`, id, slug)
		return
	}
	if r.URL.Path == "/api/v1/projects" && r.Method == "POST" {
		var p struct {
			Slug string `json:"slug"`
		}
		json.NewDecoder(r.Body).Decode(&p)
		if m.projects == nil {
			m.projects = map[string]string{}
		}
		id := fixtureUUID
		if len(m.projects) > 0 {
			id = fmt.Sprintf("60000000-0000-4000-8000-%012d", len(m.projects)+1)
		}
		m.projects[p.Slug] = id
		if strings.HasSuffix(p.Slug, "-p1") {
			switch m.mode {
			case "project_lost_ack":
				connection, _, _ := w.(http.Hijacker).Hijack()
				_ = connection.Close()
				return
			case "project_malformed_ack":
				w.WriteHeader(201)
				fmt.Fprint(w, "{")
				return
			}
		}
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"id":%q,"slug":%q}`, id, p.Slug)
		return
	}
	if r.URL.Path == "/api/v1/apps" && r.Method == "POST" {
		var body struct {
			Name, Image string
			Replicas    int
			Project     string `json:"project_slug"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.next++
		a := replayApp{ID: fmt.Sprintf("40000000-0000-4000-8000-%012d", m.next), Name: body.Name, ProjectID: m.projects[body.Project], Image: body.Image, ObservedImage: body.Image, Replicas: 1, DesiredGeneration: 1, ObservedGeneration: 1, DesiredRunState: "running", ObservedState: "running"}
		m.apps[a.Name] = a
		w.Header().Set("ETag", fmt.Sprintf(`"app:%s:1"`, a.ID))
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(a)
		return
	}
	a, exists := m.apps[name]
	if !exists {
		w.WriteHeader(404)
		return
	}
	tag := fmt.Sprintf(`"app:%s:%d"`, a.ID, a.DesiredGeneration)
	if r.Method == "GET" {
		if tail == "deployments" {
			entries := m.history[name]
			if entries == nil {
				entries = []historyEntry{}
			}
			if m.mode == "duplicate_history" && len(entries) == 3 {
				entries = append([]historyEntry(nil), entries...)
				entries[2] = entries[0]
			}
			json.NewEncoder(w).Encode(map[string]any{"deployments": entries, "limit": 100, "next_cursor": nil})
			return
		}
		if strings.HasPrefix(tail, "deployments/") {
			id := strings.TrimPrefix(tail, "deployments/")
			for _, d := range m.history[name] {
				if d.ID == id {
					b, _ := json.Marshal(d)
					var v map[string]any
					json.Unmarshal(b, &v)
					v["rollback_source_deployment_id"] = m.rollback[id]
					json.NewEncoder(w).Encode(v)
					return
				}
			}
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", tag)
		if m.foreign && name == m.g.RunID+"-foreign" {
			m.foreignReads++
			if m.mode == "foreign_pending" && m.foreignReads <= 2 {
				a.ObservedState = "reconciling"
				json.NewEncoder(w).Encode(a)
				return
			}
			b, _ := json.Marshal(a)
			var v map[string]any
			json.Unmarshal(b, &v)
			v["reconcile_error_code"] = "ownership_conflict"
			json.NewEncoder(w).Encode(v)
			return
		}
		json.NewEncoder(w).Encode(a)
		return
	}
	if tail == "deploy" || strings.HasSuffix(tail, "/rollback") {
		var body struct{ Image string }
		if r.Body != nil {
			json.NewDecoder(r.Body).Decode(&body)
		}
		source := ""
		if tail != "deploy" {
			source = strings.TrimSuffix(strings.TrimPrefix(tail, "deployments/"), "/rollback")
			body.Image = m.g.FixtureA
		}
		key := r.Header.Get("Idempotency-Key")
		ack, seen := m.keys[key]
		if seen && m.mode == "registry_terminal_changed" {
			m.history[name][0].Status = "succeeded"
		}
		if seen && m.mode == "registry_duplicate_history" {
			m.history[name] = append(m.history[name], m.history[name][0])
		}
		if seen && m.mode == "registry_intent_changed" {
			a.Replicas = 2
			m.apps[name] = a
		}
		if seen && m.mode == "registry_wrong_ack" {
			ack.ID = "50000000-0000-4000-8000-000000999999"
		}
		if seen && body.Image != m.keyImage[key] {
			w.WriteHeader(409)
			return
		}
		if !seen {
			if r.Header.Get("If-Match") != tag {
				w.WriteHeader(412)
				return
			}
			a.DesiredGeneration++
			a.ObservedGeneration = a.DesiredGeneration
			a.Image = body.Image
			a.ObservedImage = body.Image
			m.apps[name] = a
			m.mutations++
			ack = acceptance{ID: fmt.Sprintf("50000000-0000-4000-8000-%012d", m.mutations), Application: name, Generation: a.DesiredGeneration, Status: "accepted"}
			m.keys[key] = ack
			m.keyImage[key] = body.Image
			m.rollback[ack.ID] = source
			m.history[name] = append(m.history[name], historyEntry{ID: ack.ID, Generation: ack.Generation, Status: "succeeded", Image: body.Image, Resolved: body.Image})
		}
		w.Header().Set("ETag", fmt.Sprintf(`"app:%s:%d"`, a.ID, ack.Generation))
		w.Header().Set("Location", "/api/v1/apps/"+name+"/deployments/"+ack.ID)
		w.WriteHeader(202)
		json.NewEncoder(w).Encode(ack)
		return
	}
	if r.Header.Get("If-Match") != tag {
		w.WriteHeader(412)
		return
	}
	if r.Method == "DELETE" {
		delete(m.apps, name)
		delete(m.history, name)
		m.deletes++
		w.WriteHeader(202)
		return
	}
	if tail == "scale" || r.Method == "PATCH" {
		if tail == "scale" {
			var b struct{ Replicas int }
			json.NewDecoder(r.Body).Decode(&b)
			if b.Replicas != a.Replicas {
				a.DesiredGeneration++
				a.Replicas = b.Replicas
			}
		} else {
			a.DesiredGeneration++
		}
		a.ObservedGeneration = a.DesiredGeneration
		m.apps[name] = a
		m.mutations++
		w.Header().Set("ETag", fmt.Sprintf(`"app:%s:%d"`, a.ID, a.DesiredGeneration))
		w.WriteHeader(202)
		if r.Method == "PATCH" {
			_ = json.NewEncoder(w).Encode(a)
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"operation": "scale", "resource": name, "status": "accepted", "generation": a.DesiredGeneration})
		}
		return
	}
	w.WriteHeader(500)
}
func liveModelOptions(t *testing.T, mode string) (LiveCaseOptions, *liveModel) {
	t.Helper()
	g := testLabGuard(t)
	m := &liveModel{g: g, mode: mode, apps: map[string]replayApp{}, history: map[string][]historyEntry{}, keys: map[string]acceptance{}, keyImage: map[string]string{}, rollback: map[string]string{}, streamCount: map[string]int{}}
	api := httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(api.Close)
	j, err := openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.close() })
	labKey := Credential{strings.Repeat("b", 64)}
	lab := httptest.NewServer(&LabAgent{guard: g, key: labKey, backend: m, journal: j})
	t.Cleanup(lab.Close)
	return LiveCaseOptions{Guard: g, Expected: observerOptions("").Expected, APIBase: api.URL, LabBase: lab.URL, APIKey: Credential{strings.Repeat("k", 64)}, LabKey: labKey, Case: CoreCases, Disposable: true, SingleController: true}, m
}
func TestLiveCoreRealHTTPProtocolModel(t *testing.T) {
	o, m := liveModelOptions(t, "")
	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r := RunLiveCases(ctx, o, &output)
	if r.End != "completed_subset" || r.Qualification != NotQualified || len(r.Checks) != 5 {
		t.Fatalf("core not complete: %+v\n%s", r, output.String())
	}
	if m.deletes < 5 || m.streamTotal != 0 {
		t.Fatal("fixture finalization/stream cancellation missing")
	}
	for _, secret := range []string{o.APIKey.value, o.LabKey.value, o.Guard.AppRoot, o.Guard.EngineID, o.Guard.ControlServiceID, "OPS_MARKER", "private-log"} {
		if bytes.Contains(output.Bytes(), []byte(secret)) {
			t.Fatal("private input leaked")
		}
	}
	var last uint64
	decoder := json.NewDecoder(&output)
	for decoder.More() {
		var e LiveEvent
		if decoder.Decode(&e) != nil || e.Sequence != last+1 || e.ElapsedNS < 0 {
			t.Fatal("bad evidence sequence")
		}
		last = e.Sequence
	}
}
func TestLiveSSEPermitsBoundedServerSideLeaseRelease(t *testing.T) {
	o, m := liveModelOptions(t, "delayed_release")
	o.Case = SSECase
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r := RunLiveCases(ctx, o, io.Discard)
	if r.End != "completed_subset" || r.Qualification != NotQualified {
		t.Fatalf("legitimate asynchronous lease release failed: %+v", r)
	}
	// The model releases the last stream on its own goroutine, after the
	// client has already finished.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		m.mu.Lock()
		open := m.streamTotal
		m.mu.Unlock()
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("streams left open")
		}
	}
}

func TestLiveSSEPartialEventIsNotAdmission(t *testing.T) {
	o, _ := liveModelOptions(t, "partial_event")
	o.Case = SSECase
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if r := RunLiveCases(ctx, o, io.Discard); r.End == "completed_subset" {
		t.Fatal("an event without its blank line was delivered")
	}
}

func TestLiveNegativeCasesCannotProduceCompletion(t *testing.T) {
	for _, mode := range []string{"marker_corrupt", "duplicate_history", "missing_limits", "missing_runtime_proof"} {
		t.Run(mode, func(t *testing.T) {
			o, _ := liveModelOptions(t, mode)
			var output bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r := RunLiveCases(ctx, o, &output)
			if r.End == "completed_subset" || r.Qualification != NotQualified || !r.RecordedFailure {
				t.Fatalf("false success for %s: %+v", mode, r)
			}
		})
	}
}
func TestLiveCancellationAndCollectorFailureStopBeforeMutation(t *testing.T) {
	o, m := liveModelOptions(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := RunLiveCases(ctx, o, io.Discard)
	if r.End == "completed_subset" || len(m.apps) != 0 {
		t.Fatal("cancelled run mutated")
	}
	o, m = liveModelOptions(t, "")
	r = RunLiveCases(context.Background(), o, alwaysBrokenWriter{})
	if r.End != "invalid" || len(m.apps) != 0 {
		t.Fatal("unrecorded fixture was created")
	}
}

type alwaysBrokenWriter struct{}

func (alwaysBrokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
