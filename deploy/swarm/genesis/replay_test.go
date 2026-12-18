package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const fixtureUUID = "20000000-0000-4000-8000-000000000001"
const deploymentUUID = "30000000-0000-4000-8000-000000000001"

var replayTestImage = "example/fixture@" + testDigest("fixture-image")

type replayFixture struct {
	mu                      sync.Mutex
	mode                    string
	name, etag, key, body   string
	created                 bool
	posts, effects, deletes int
	historyReads            int
	fixtureEnv              map[string]string
}

func (f *replayFixture) handle(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/v1/") && !strings.HasPrefix(r.URL.Path, "/api/v1/apps") {
		if f.mode == "hang-version" && r.URL.Path == "/api/v1/version" {
			<-r.Context().Done()
			return
		}
		healthyHandler(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("k", 64) {
		w.WriteHeader(401)
		return
	}
	if f.mode == "hang-deploy" && r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deploy") {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "DELETE" {
		f.deletes++
		w.WriteHeader(500)
		return
	}
	if r.Method == "POST" && r.URL.Path == "/api/v1/apps" {
		var body struct {
			Name, Image, Project_slug string
			Replicas                  int
			Expose                    bool
			Env                       map[string]string `json:"env_vars"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.name = body.Name
		f.created = true
		f.fixtureEnv = body.Env
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(f.app())
		return
	}
	if !f.created {
		if f.mode == "collision" {
			w.WriteHeader(200)
			fmt.Fprint(w, `{"id":"foreign"}`)
		} else {
			w.WriteHeader(404)
		}
		return
	}
	if r.URL.Path != "/api/v1/apps/"+f.name && !strings.HasPrefix(r.URL.Path, "/api/v1/apps/"+f.name+"/") {
		w.WriteHeader(404)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/api/v1/apps/"+f.name {
		if f.mode == "body-too-large" {
			fmt.Fprint(w, strings.Repeat("x", 65537))
			return
		}
		app := f.app()
		tag := fmt.Sprintf(`"app:%s:%d"`, app.ID, app.DesiredGeneration)
		if f.mode == "bad-etag" {
			tag = `"app:wrong:1"`
		}
		w.Header().Set("ETag", tag)
		_ = json.NewEncoder(w).Encode(app)
		return
	}
	if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deploy") {
		f.posts++
		if f.mode == "upstream-reject" {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"private":"do-not-echo"}`)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.posts == 1 {
			f.etag = r.Header.Get("If-Match")
			f.key = r.Header.Get("Idempotency-Key")
			f.body = body["image"]
			f.effects++
		} else if f.etag != r.Header.Get("If-Match") || f.key != r.Header.Get("Idempotency-Key") || f.body != body["image"] {
			w.WriteHeader(412)
			return
		}
		ack := acceptance{ID: deploymentUUID, Application: f.name, Generation: 2, Status: "accepted"}
		if f.mode == "bad-upstream-ack" {
			ack.Generation = 3
		}
		if f.mode == "replay-wrong-id" && f.posts > 1 {
			ack.ID = "30000000-0000-4000-8000-000000000002"
		}
		w.Header().Set("ETag", `"app:`+fixtureUUID+`:2"`)
		w.Header().Set("Location", "/api/v1/apps/"+f.name+"/deployments/"+ack.ID)
		if f.mode == "missing-location" {
			w.Header().Del("Location")
		}
		w.WriteHeader(202)
		_ = json.NewEncoder(w).Encode(ack)
		return
	}
	if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/deployments") {
		entries := []historyEntry{}
		if f.effects > 0 {
			f.historyReads++
			entry := historyEntry{ID: deploymentUUID, Generation: 2, Status: "succeeded", Image: replayTestImage, Resolved: replayTestImage}
			switch f.mode {
			case "history-wrong-id":
				entry.ID = "30000000-0000-4000-8000-000000000002"
			case "history-wrong-generation":
				entry.Generation = 3
			case "terminal-failed":
				entry.Status = "failed"
			case "never-converges":
				entry.Status = "applying"
			case "progression":
				statuses := []string{"pending", "building", "in_progress", "applying", "success"}
				entry.Status = statuses[min(f.historyReads-1, len(statuses)-1)]
			case "unknown-status":
				entry.Status = "unknown"
			}
			entries = append(entries, entry)
			if f.mode == "duplicate-history" {
				entries = append(entries, entry)
			}
		}
		var next *string
		if f.mode == "history-next" && f.effects > 0 {
			value := "hidden-record"
			next = &value
		}
		_ = json.NewEncoder(w).Encode(struct {
			Entries []historyEntry `json:"deployments"`
			Limit   int            `json:"limit"`
			Next    *string        `json:"next_cursor"`
		}{entries, 100, next})
		return
	}
	w.WriteHeader(404)
}

func (f *replayFixture) app() replayApp {
	app := replayApp{ID: fixtureUUID, ProjectID: "00000000-0000-0000-0000-000000000001", Name: f.name, Image: replayTestImage, ObservedImage: replayTestImage, DesiredGeneration: 1, ObservedGeneration: 1, ObservedState: "running", DesiredRunState: "running", Replicas: 1}
	if f.effects > 0 {
		app.DesiredGeneration = 2
		app.ObservedGeneration = 2
	}
	if f.posts > 1 {
		switch f.mode {
		case "wrong-app-id":
			app.ID = "20000000-0000-4000-8000-000000000002"
		case "extra-generation":
			app.DesiredGeneration = 3
		case "never-converges":
			app.ObservedGeneration = 1
			app.ObservedState = "reconciling"
		}
	}
	return app
}

func replayOptions(base string) ReplayOptions {
	return ReplayOptions{Disposable: true, BaseURL: base, TargetPlatform: LinuxARM64, Expected: observerOptions("").Expected, Credential: Credential{value: strings.Repeat("k", 64)}, Image: replayTestImage, Timeout: time.Second, RequestTimeout: 100 * time.Millisecond, PollInterval: time.Millisecond}
}

func TestRealRelaySyntheticAPISingleEffect(t *testing.T) {
	fixture := &replayFixture{}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	r := ReplayLostResponse(context.Background(), replayOptions(server.URL))
	if r.End != "completed" || r.Qualification != NotQualified || r.Outcome != "rehearsal" || !r.Converged || r.HistoryCount != 1 || r.GenerationBefore != 1 || r.GenerationAfter != 2 || r.AppID != fixtureUUID || r.DeploymentID != deploymentUUID || len(r.Receipts) != 3 {
		t.Fatalf("case incomplete: %+v", r)
	}
	if r.Receipts[0].UpstreamHTTP != 202 || r.Receipts[0].Verdict != Pass || !r.Receipts[1].ClientEOF || r.Receipts[1].DownstreamBytes != 0 {
		t.Fatal("real accepted-response loss not distinguished")
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.effects != 1 || fixture.posts != 2 || fixture.deletes != 0 {
		t.Fatal("unexpected mutation scope")
	}
	encoded, _ := json.Marshal(r)
	for _, private := range []string{fixture.key, strings.Repeat("k", 64), server.URL, replayTestImage, "do-not-echo"} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatal("private request data leaked")
		}
	}
}

func TestReplayWaitsThroughDocumentedDeploymentStates(t *testing.T) {
	fixture := &replayFixture{mode: "progression"}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	r := ReplayLostResponse(context.Background(), replayOptions(server.URL))
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if r.End != "completed" || !r.Converged || fixture.historyReads != 5 || fixture.effects != 1 {
		t.Fatal("documented transition treated as failure", r)
	}
}

func TestCampaignReplayRecordsTransportFailureAndCancellation(t *testing.T) {
	const run = "genesis-aaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name     string
		platform Platform
		reason   string
	}{
		{"transport", LinuxAMD64, "preflight_transport"},
		{"cancelled", LinuxARM64, "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := controllerTestOptions()
			o.TargetPlatform = tc.platform
			o.Campaign = &CampaignInputs{Guard: LabGuard{RunID: run}}
			b := newCampaignRuntime(o)
			b.http = newHTTPController(o)
			defer b.http.close()
			b.direct = newHTTPController(o)
			defer b.direct.close()
			b.lab = &LabClient{}
			b.live = &liveCases{o: LiveCaseOptions{Guard: o.Campaign.Guard}, caseID: RuntimeCase, start: time.Now()}

			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			calls := 0
			const privateError = "private transport diagnostic"
			b.direct.client.Transport = proofRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != "/api/v1/version" || r.Method != "GET" || r.Header.Get("Authorization") != "" {
					t.Fatal("unexpected request made before build identity was verified")
				}
				if tc.name == "cancelled" {
					stop()
					return nil, r.Context().Err()
				}
				return nil, errors.New(privateError)
			})
			action := ScheduledAction{Scenario: LostResponse, Fault: true, BudgetNS: int64(5 * time.Minute)}
			var evidence bytes.Buffer
			sink := campaignSink{w: &evidence, run: run, clock: realCampaignClock{}, start: time.Now(), active: &action}
			checks, err := b.scenario(ctx, action, sink.emit)
			if err == nil || len(checks) != 0 || sink.failed || calls != 1 {
				t.Fatal("replay did not fail closed with a writable evidence stream")
			}
			if bytes.Contains(evidence.Bytes(), []byte(privateError)) {
				t.Fatal("raw transport error leaked into campaign evidence")
			}
			lines := bytes.Split(bytes.TrimSpace(evidence.Bytes()), []byte("\n"))
			var last struct {
				Type     string     `json:"type"`
				Scenario ScenarioID `json:"scenario"`
				Reason   string     `json:"reason"`
			}
			if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil {
				t.Fatal(err)
			}
			if last.Type != "failed" || last.Scenario != LostResponse || last.Reason != tc.reason {
				t.Fatalf("failure evidence type %q, scenario %q, reason %q; want %q", last.Type, last.Scenario, last.Reason, tc.reason)
			}
			if tc.name == "transport" {
				var probe CampaignEvent
				if len(lines) < 3 || json.Unmarshal(lines[len(lines)-2], &probe) != nil ||
					probe.Type != "probe" || probe.Probe == nil || probe.Probe.Probe != VersionProbe ||
					probe.Probe.HTTP != 0 || probe.Probe.Status != Unavailable {
					t.Fatal("failed version probe not recorded before the failure reason")
				}
			}
		})
	}
}

func TestReplayOperationsFixtureUsesOnlySyntheticEnvironment(t *testing.T) {
	f := &replayFixture{}
	server := httptest.NewServer(http.HandlerFunc(f.handle))
	defer server.Close()
	o := replayOptions(server.URL)
	o.FixtureMarker = "genesis-aaaaaaaaaaaaaaaa"
	r := ReplayLostResponse(context.Background(), o)
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.End != "completed" || len(f.fixtureEnv) != 2 || f.fixtureEnv["OPS_MARKER"] != o.FixtureMarker || f.fixtureEnv["OPS_CRASH"] != "0" {
		t.Fatal("operations fixture configuration lost")
	}
}

func TestReplayRejectsArbitraryEnvironmentMarker(t *testing.T) {
	o := replayOptions("http://127.0.0.1:1")
	o.FixtureMarker = "private arbitrary value"
	r := ReplayLostResponse(context.Background(), o)
	if r.Reason != "configuration" || r.FixtureName != "" {
		t.Fatal("arbitrary marker accepted")
	}
}

func TestReplayNegativeAPIAndIdentityCases(t *testing.T) {
	for mode, expected := range map[string]string{
		"collision": "fixture_exists_or_unknown", "upstream-reject": "upstream_not_accepted", "bad-upstream-ack": "upstream_not_accepted", "missing-location": "upstream_not_accepted",
		"replay-wrong-id": "replay_acceptance_mismatch", "duplicate-history": "history_identity_or_duplicate", "history-wrong-id": "history_identity_or_duplicate", "history-wrong-generation": "history_identity_or_duplicate",
		"wrong-app-id": "application_identity_or_generation", "extra-generation": "application_identity_or_generation", "terminal-failed": "deployment_terminal_failure", "unknown-status": "deployment_status",
		"history-next": "history_read", "bad-etag": "application_etag", "body-too-large": "application_read", "never-converges": "deadline_or_cancelled", "hang-deploy": "upstream_not_accepted",
	} {
		t.Run(mode, func(t *testing.T) {
			fixture := &replayFixture{mode: mode}
			server := httptest.NewServer(http.HandlerFunc(fixture.handle))
			defer server.Close()
			o := replayOptions(server.URL)
			o.Timeout = 500 * time.Millisecond
			o.RequestTimeout = 100 * time.Millisecond
			start := time.Now()
			r := ReplayLostResponse(context.Background(), o)
			if r.End == "completed" || r.Reason != expected || r.Converged || r.Qualification != NotQualified || time.Since(start) > time.Second {
				t.Fatalf("bad case passed/unbounded: %+v", r)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.deletes != 0 {
				t.Fatal("foreign cleanup attempted")
			}
			if mode == "collision" && fixture.created {
				t.Fatal("existing resource adopted")
			}
			if mode == "upstream-reject" && (len(r.Receipts) != 1 || r.Receipts[0].Verdict != Invalid || r.Receipts[0].UpstreamHTTP != 503) {
				t.Fatal("accidental failure treated as accepted loss")
			}
		})
	}
}

func TestReplayGuardCancellationAndIdentityPreflight(t *testing.T) {
	for _, mutate := range []func(*ReplayOptions){func(o *ReplayOptions) { o.Disposable = false }, func(o *ReplayOptions) { o.BaseURL = "http://example.com:80" }, func(o *ReplayOptions) { o.Image = "fixture:latest" }, func(o *ReplayOptions) { o.Image = strings.Repeat("a", 256) + "@" + testDigest("fixture-image") }, func(o *ReplayOptions) { o.Credential = Credential{} }, func(o *ReplayOptions) { o.Timeout = 11 * time.Minute }} {
		o := replayOptions("http://127.0.0.1:1")
		mutate(&o)
		r := ReplayLostResponse(context.Background(), o)
		if r.Reason != "configuration" || r.End != "invalid" {
			t.Fatal("unsafe configuration accepted")
		}
	}
	fixture := &replayFixture{}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	o := replayOptions(server.URL)
	o.Expected.Version = "wrong"
	r := ReplayLostResponse(context.Background(), o)
	if r.End != "invalid" || fixture.created {
		t.Fatal("wrong build received mutation/credential")
	}
	fixture = &replayFixture{mode: "hang-version"}
	slow := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer slow.Close()
	o = replayOptions(slow.URL)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	r = ReplayLostResponse(ctx, o)
	if r.End != "invalid" || r.Reason != "deadline_or_cancelled" {
		t.Fatal("cancellation lost", r)
	}
}

func TestClientRequiresZeroBytesEOFNotAnyFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202); fmt.Fprint(w, `{"accepted":true}`) }))
	defer server.Close()
	eof, n, err := requestActualLoss(context.Background(), strings.TrimPrefix(server.URL, "http://"), "/deploy", []byte(`{}`), "tag", "private-key", "private-credential", time.Second)
	if eof || n != 1 || err == nil {
		t.Fatal("ordinary response mistaken for loss")
	}
}
