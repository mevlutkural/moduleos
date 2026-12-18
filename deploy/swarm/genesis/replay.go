package genesis

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

const ReplayVersion = "genesis-lost-response-rehearsal-v1"

var uuidText = regexp.MustCompile(`^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$`)
var pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
var errReplayTransport = replayError("api_transport")

type ReplayOptions struct {
	observeAPI                            func(string, string, []byte, string, string, string, apiResponse) error
	client                                *http.Client // optional existing loopback client owned by the campaign
	Disposable                            bool
	BaseURL                               string
	TargetPlatform                        Platform
	Expected                              ExpectedBuild
	Credential                            Credential
	Image                                 string                          // existing immutable fixture; no pull/build/registry provisioning
	FixtureMarker                         string                          // operations fixture marker, generated when empty; not arbitrary environment input
	FixtureRun                            string                          // optional guarded campaign run; fixes its one replay fixture name
	Observe                               func(Kind, ReplayReceipt) error // synchronous evidence, never a shell hook
	Timeout, RequestTimeout, PollInterval time.Duration
}

type ReplayReceipt struct {
	Check           CheckID `json:"check"`
	Verdict         Verdict `json:"verdict"`
	ElapsedNS       int64   `json:"elapsed_ns"`
	UpstreamHTTP    int     `json:"upstream_http"`
	ClientEOF       bool    `json:"client_eof"`
	DownstreamBytes int     `json:"downstream_bytes"`
}

type ReplayResult struct {
	Schema           string          `json:"schema"`
	Outcome          string          `json:"outcome"`
	Qualification    Outcome         `json:"qualification"`
	End              string          `json:"end"`
	Reason           string          `json:"reason"`
	Correlation      string          `json:"correlation"`
	TargetPlatform   Platform        `json:"target_platform"`
	Expected         ExpectedBuild   `json:"expected"`
	FixtureName      string          `json:"fixture_name"`
	AppID            string          `json:"app_id,omitempty"`
	DeploymentID     string          `json:"deployment_id,omitempty"`
	GenerationBefore int64           `json:"generation_before"`
	GenerationAfter  int64           `json:"generation_after"`
	HistoryCount     int             `json:"history_count"`
	Converged        bool            `json:"converged"`
	ElapsedNS        int64           `json:"elapsed_ns"`
	Receipts         []ReplayReceipt `json:"receipts"`
}

type replayApp struct {
	ID                 string `json:"id"`
	ProjectID          string `json:"project_id"`
	Name               string `json:"name"`
	Image              string `json:"image"`
	ObservedImage      string `json:"observed_image,omitempty"`
	DesiredGeneration  int64  `json:"desired_generation"`
	ObservedGeneration int64  `json:"observed_generation"`
	ObservedState      string `json:"observed_state"`
	DesiredRunState    string `json:"desired_run_state"`
	Replicas           int    `json:"replicas"`
}
type acceptance struct {
	ID          string `json:"deployment_id"`
	Application string `json:"application"`
	Generation  int64  `json:"target_generation"`
	Status      string `json:"status"`
}
type historyEntry struct {
	ID         string `json:"id"`
	Generation int64  `json:"target_generation"`
	Status     string `json:"status"`
	Image      string `json:"image"`
	Resolved   string `json:"resolved_image,omitempty"`
}
type apiResponse struct {
	code    int
	header  http.Header
	body    []byte
	latency int64
}
type replayAPI struct {
	base, key string
	client    *http.Client
	timeout   time.Duration
	calls     atomic.Int64
	observe   func(string, string, []byte, string, string, string, apiResponse) error
	authClass string
}

func replayError(reason string) error { return errors.New(reason) } // callers use only fixed internal codes

func (a *replayAPI) call(ctx context.Context, method, path string, body []byte, etag, key string, auth bool) (apiResponse, error) {
	start := time.Now()
	if a.calls.Add(1) > 1024 {
		return apiResponse{}, replayError("request_budget")
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return apiResponse{}, replayError("api_request")
	}
	if auth {
		r.Header.Set("Authorization", "Bearer "+a.key)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		r.Header.Set("If-Match", etag)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	response, err := a.client.Do(r)
	if err != nil {
		if !auth && a.observe != nil {
			if e := a.observe(method, path, body, etag, key, a.authClass, apiResponse{latency: int64(time.Since(start))}); e != nil {
				return apiResponse{}, e
			}
		}
		return apiResponse{}, errReplayTransport
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 65537))
	if err != nil || len(data) > 65536 {
		return apiResponse{}, replayError("api_body")
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if (response.StatusCode == 200 || response.StatusCode == 201 || response.StatusCode == 202) && (media != "application/json" || (response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity")) {
		return apiResponse{}, replayError("api_body")
	}
	result := apiResponse{response.StatusCode, response.Header, data, int64(time.Since(start))}
	if a.observe != nil {
		class := a.authClass
		if class == "" {
			class = "primary"
		}
		if e := a.observe(method, path, body, etag, key, class, result); e != nil {
			return apiResponse{}, e
		}
	}
	return result, nil
}

// selected rejects duplicate JSON and missing/aliased relevant fields while
// allowing unrelated documented public/redacted fields. Nothing raw is logged.
func selected(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if uniqueValue(d, 0) != nil {
		return replayError("api_json")
	}
	if _, err := d.Token(); err != io.EOF {
		return replayError("api_json")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return replayError("api_json")
	}
	keep := make(map[string]json.RawMessage)
	typ := reflect.TypeOf(target).Elem()
	for i := 0; i < typ.NumField(); i++ {
		name, optional, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		value, ok := fields[name]
		if !ok && optional == "omitempty" {
			continue
		}
		if !ok {
			return replayError("api_json")
		}
		keep[name] = value
	}
	data, _ = json.Marshal(keep)
	if strict(data, target) != nil {
		return replayError("api_json")
	}
	return nil
}

func (a *replayAPI) app(ctx context.Context, path string) (replayApp, string, error) {
	r, err := a.call(ctx, "GET", path, nil, "", "", true)
	var app replayApp
	if err != nil || r.code != 200 || selected(r.body, &app) != nil {
		return app, "", replayError("application_read")
	}
	tag := fmt.Sprintf(`"app:%s:%d"`, app.ID, app.DesiredGeneration)
	if len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != tag {
		return app, "", replayError("application_etag")
	}
	return app, tag, nil
}

func (a *replayAPI) history(ctx context.Context, path string) ([]historyEntry, error) {
	r, err := a.call(ctx, "GET", path+"/deployments?limit=100", nil, "", "", true)
	var page struct {
		Deployments []json.RawMessage `json:"deployments"`
		Limit       int               `json:"limit"`
		Next        json.RawMessage   `json:"next_cursor"`
	}
	// next_cursor is required and explicitly null, unlike ordinary scalar null.
	if err != nil || r.code != 200 {
		return nil, replayError("history_read")
	}
	d := json.NewDecoder(bytes.NewReader(r.body))
	d.DisallowUnknownFields()
	if d.Decode(&page) != nil || d.Decode(new(any)) != io.EOF || page.Deployments == nil || page.Limit != 100 || !bytes.Equal(bytes.TrimSpace(page.Next), []byte("null")) {
		return nil, replayError("history_read")
	}
	unique := json.NewDecoder(bytes.NewReader(r.body))
	if uniqueValue(unique, 0) != nil {
		return nil, replayError("history_read")
	}
	entries := make([]historyEntry, 0, len(page.Deployments))
	for _, body := range page.Deployments {
		var entry historyEntry
		if selected(body, &entry) != nil {
			return nil, replayError("history_read")
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func imageDigest(image string) string {
	_, value, ok := strings.Cut(image, "@")
	if !ok || !digest.MatchString(value) {
		return ""
	}
	return value
}

func pollReplay(ctx context.Context, interval time.Duration, probe func() (bool, error)) error {
	for {
		if ctx.Err() != nil {
			return replayError("deadline_or_cancelled")
		}
		done, err := probe()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return replayError("deadline_or_cancelled")
		case <-timer.C:
		}
	}
}

// ReplayLostResponse creates one unique API-owned fixture, never adopts/deletes
// existing resources. It exercises a real local one-shot relay and remote API.
// It proves only the stated API observations, not all runtime effects or gates.
func ReplayLostResponse(parent context.Context, o ReplayOptions) (result ReplayResult) {
	start := time.Now()
	result = ReplayResult{Schema: ReplayVersion, Outcome: "rehearsal", Qualification: NotQualified, End: "invalid", Reason: "configuration", Receipts: []ReplayReceipt{}}
	defer func() { result.ElapsedNS = int64(time.Since(start)) }()
	validation := ObserverOptions{BaseURL: o.BaseURL, TargetPlatform: o.TargetPlatform, Expected: o.Expected, Duration: time.Second, Interval: time.Second, RequestTimeout: o.RequestTimeout}
	base, _, err := validation.validate()
	if err != nil || parent == nil || !o.Disposable || len(o.Credential.value) < 32 || o.Timeout <= 0 || o.Timeout > 10*time.Minute || o.PollInterval < time.Millisecond || o.PollInterval > 5*time.Second || len(o.Image) > 255 || !pinnedImage.MatchString(o.Image) || strings.Contains(o.Image, "://") || strings.Contains(o.Image, "//") {
		return
	}
	if o.FixtureMarker != "" && !regexp.MustCompile(`^genesis-[a-f0-9]{16}$`).MatchString(o.FixtureMarker) {
		return
	}
	var random [24]byte
	if _, err = rand.Read(random[:]); err != nil {
		return
	}
	result.Correlation = hex.EncodeToString(random[:12])
	result.TargetPlatform = o.TargetPlatform
	result.Expected = o.Expected
	result.FixtureName = "genesis-replay-" + result.Correlation
	if o.FixtureRun != "" {
		if !labRun.MatchString(o.FixtureRun) || o.FixtureMarker != o.FixtureRun {
			result.End = "configuration_invalid"
			return result
		}
		result.FixtureName = o.FixtureRun + "-replay"
	}
	idempotency := "genesis-replay-" + hex.EncodeToString(random[12:])
	ctx, cancel := context.WithTimeout(parent, o.Timeout)
	defer cancel()
	client := o.client
	if client == nil {
		var transport *http.Transport
		client, transport = loopbackClient(base, o.RequestTimeout)
		defer transport.CloseIdleConnections()
	}
	api := &replayAPI{base: base, key: o.Credential.value, client: client, timeout: o.RequestTimeout, observe: o.observeAPI, authClass: "primary"}
	fail := func(reason string, product bool) {
		result.Reason = reason
		assertion := reason == "application_identity_or_generation" || reason == "history_identity_or_duplicate" || reason == "deployment_terminal_failure" || reason == "deployment_status" || reason == "replay_acceptance_mismatch"
		if product && assertion {
			result.End = "failed"
		}
		if ctx.Err() != nil {
			result.End = "invalid"
			result.Reason = "deadline_or_cancelled"
		}
	}
	for _, probe := range []ProbeID{VersionProbe, LiveProbe, ReadyProbe} {
		r, err := api.call(ctx, "GET", "/api/v1/"+string(probe), nil, "", "", false)
		if errors.Is(err, errReplayTransport) {
			fail("preflight_transport", false)
			return
		}
		if err != nil || validateProbe(probe, r.code, "application/json", "", r.body, o.Expected) != Healthy {
			fail("preflight_identity_or_readiness", false)
			return
		}
	}
	path := "/api/v1/apps/" + result.FixtureName
	r, err := api.call(ctx, "GET", path, nil, "", "", true)
	if err != nil || r.code != 404 {
		fail("fixture_exists_or_unknown", false)
		return
	}
	marker := o.FixtureMarker
	if marker == "" {
		marker = "genesis-" + result.Correlation[:16] // the fixture does not start without one
	}
	env := map[string]string{"OPS_MARKER": marker, "OPS_CRASH": "0"}
	create, _ := json.Marshal(struct {
		Name     string            `json:"name"`
		Project  string            `json:"project_slug"`
		Image    string            `json:"image"`
		Replicas int               `json:"replicas"`
		Expose   bool              `json:"expose"`
		Env      map[string]string `json:"env_vars,omitempty"`
	}{result.FixtureName, "root", o.Image, 1, false, env})
	r, err = api.call(ctx, "POST", "/api/v1/apps", create, "", "", true)
	var created replayApp
	if err != nil || r.code != 201 || selected(r.body, &created) != nil || !uuidText.MatchString(created.ID) || !uuidText.MatchString(created.ProjectID) || created.Name != result.FixtureName || created.DesiredGeneration != 1 {
		fail("fixture_create", false)
		return
	}
	result.AppID = created.ID
	validApp := func(app replayApp, generation int64) bool {
		return app.ID == created.ID && app.ProjectID == created.ProjectID && app.Name == result.FixtureName && app.DesiredGeneration == generation && app.DesiredRunState == "running" && app.Replicas == 1 && imageDigest(app.Image) == imageDigest(o.Image)
	}
	var before replayApp
	var originalETag string
	err = pollReplay(ctx, o.PollInterval, func() (bool, error) {
		var err error
		before, originalETag, err = api.app(ctx, path)
		if err != nil {
			return false, err
		}
		if !validApp(before, 1) {
			return false, replayError("application_identity_or_generation")
		}
		return before.ObservedGeneration == 1 && before.ObservedState == "running" && imageDigest(before.ObservedImage) == imageDigest(o.Image), nil
	})
	if err != nil {
		fail(err.Error(), false)
		return
	}
	history, err := api.history(ctx, path)
	if err != nil || len(history) != 0 {
		fail("fixture_history_not_empty", false)
		return
	}
	result.GenerationBefore = 1
	payload, _ := json.Marshal(struct {
		Image string `json:"image"`
	}{o.Image})
	ack, receipt, eof, n, err := dropAcceptedResponseObserved(ctx, api, path+"/deploy", payload, originalETag, idempotency, result.FixtureName, o.Observe)
	receipt.ElapsedNS = int64(time.Since(start))
	result.Receipts = append(result.Receipts, receipt)
	if receipt.Verdict != Pass {
		fail("upstream_not_accepted", false)
		return
	}
	result.DeploymentID = ack.ID
	clientReceipt := ReplayReceipt{Check: ClientLostResponse, Verdict: Invalid, ElapsedNS: int64(time.Since(start)), ClientEOF: eof, DownstreamBytes: n}
	if eof && n == 0 {
		clientReceipt.Verdict = Pass
	}
	result.Receipts = append(result.Receipts, clientReceipt)
	if err != nil || !eof || n != 0 {
		fail("downstream_loss_not_proven", false)
		return
	}
	if o.Observe != nil {
		for _, phase := range []Kind{Impairment, Restoration} {
			if o.Observe(phase, clientReceipt) != nil {
				fail("evidence_failed", false)
				return
			}
		}
	}
	r, err = api.call(ctx, "POST", path+"/deploy", payload, originalETag, idempotency, true)
	var replayed acceptance
	if err != nil {
		fail("replay_transport_or_body", false)
		return
	}
	if r.code != 202 || strict(r.body, &replayed) != nil || replayed != ack || len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != fmt.Sprintf(`"app:%s:2"`, created.ID) || len(r.header.Values("Location")) != 1 || r.header.Get("Location") != path+"/deployments/"+ack.ID {
		fail("replay_acceptance_mismatch", true)
		return
	}
	err = pollReplay(ctx, o.PollInterval, func() (bool, error) {
		app, _, err := api.app(ctx, path)
		if err != nil {
			return false, err
		}
		result.GenerationAfter = app.DesiredGeneration
		if !validApp(app, 2) {
			return false, replayError("application_identity_or_generation")
		}
		history, err := api.history(ctx, path)
		if err != nil {
			return false, err
		}
		result.HistoryCount = len(history)
		if len(history) != 1 || history[0].ID != ack.ID || history[0].Generation != 2 || imageDigest(history[0].Image) != imageDigest(o.Image) {
			return false, replayError("history_identity_or_duplicate")
		}
		entry := history[0]
		if entry.Status == "failed" || entry.Status == "superseded" {
			return false, replayError("deployment_terminal_failure")
		}
		if entry.Status != "pending" && entry.Status != "building" && entry.Status != "in_progress" && entry.Status != "applying" && entry.Status != "succeeded" && entry.Status != "success" {
			return false, replayError("deployment_status")
		}
		return app.ObservedGeneration == 2 && app.ObservedState == "running" && (entry.Status == "succeeded" || entry.Status == "success") && imageDigest(app.ObservedImage) == imageDigest(o.Image) && imageDigest(entry.Resolved) == imageDigest(o.Image), nil
	})
	if err != nil {
		fail(err.Error(), true)
		return
	}
	result.Converged = true
	result.End = "completed"
	result.Reason = "single_case_only"
	result.Receipts = append(result.Receipts, ReplayReceipt{Check: ReplaySingleEffect, Verdict: Pass, ElapsedNS: int64(time.Since(start))})
	return
}
