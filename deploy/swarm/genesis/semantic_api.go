package genesis

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

const semanticVersion = "genesis-observation-v1"

type TagProof struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
}
type AppProof struct {
	ID            string `json:"id"`
	Project       string `json:"project"`
	Name          string `json:"name"`
	Generation    int64  `json:"generation"`
	Observed      int64  `json:"observed"`
	Replicas      int    `json:"replicas"`
	Image         string `json:"image"`
	ObservedImage string `json:"observed_image"`
	State         string `json:"state"`
	RunState      string `json:"run_state"`
}
type DeploymentProof struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Status     string `json:"status"`
	Image      string `json:"image"`
	Resolved   string `json:"resolved"`
	Rollback   string `json:"rollback"`
	Record     string `json:"record"`
}
type APIProof struct {
	Schema              string            `json:"schema"`
	Action              string            `json:"action"`
	Name                string            `json:"name"`
	Method              string            `json:"method"`
	Auth                string            `json:"auth"`
	Request             string            `json:"request"`
	Key                 string            `json:"key"`
	IfMatch             TagProof          `json:"if_match"`
	ETag                TagProof          `json:"etag"`
	HTTP                int               `json:"http"`
	LatencyNS           int64             `json:"latency_ns"`
	Image               string            `json:"image"`
	App                 *AppProof         `json:"app,omitempty"`
	Ack                 *acceptance       `json:"ack,omitempty"`
	Deployment          *DeploymentProof  `json:"deployment,omitempty"`
	History             []DeploymentProof `json:"history,omitempty"`
	HistoryCount        int               `json:"history_count"`
	OperationGeneration int64             `json:"operation_generation"`
	Target              string            `json:"target"`
}

var semanticTag = regexp.MustCompile(`^"app:([a-f0-9-]{36}):([1-9][0-9]*)"$`)

func parseTag(v string) (TagProof, error) {
	if v == "" {
		return TagProof{}, nil
	}
	m := semanticTag.FindStringSubmatch(v)
	if len(m) != 3 || !uuidText.MatchString(m[1]) {
		return TagProof{}, errors.New("observation_invalid")
	}
	g, e := strconv.ParseInt(m[2], 10, 64)
	if e != nil {
		return TagProof{}, e
	}
	return TagProof{m[1], g}, nil
}
func appProof(a replayApp) AppProof {
	return AppProof{a.ID, a.ProjectID, a.Name, a.DesiredGeneration, a.ObservedGeneration, a.Replicas, imageDigest(a.Image), imageDigest(a.ObservedImage), a.ObservedState, a.DesiredRunState}
}
func deploymentProof(b []byte) (DeploymentProof, error) {
	var d historyEntry
	var all map[string]json.RawMessage
	var extra struct {
		Rollback string `json:"rollback_source_deployment_id,omitempty"`
	}
	if selected(b, &d) != nil || rawProofJSON(b, &all) != nil || selected(b, &extra) != nil {
		return DeploymentProof{}, errors.New("observation_invalid")
	}
	canonical, _ := json.Marshal(all)
	return DeploymentProof{d.ID, d.Generation, d.Status, imageDigest(d.Image), imageDigest(d.Resolved), extra.Rollback, hashLab(canonical)}, nil
}

// Extract only typed response observations. No raw URL/path/error, header,
// credential, environment value or idempotency token can enter this format.
func (b *campaignRuntime) recordAPI(emit func(CampaignEvent) error) func(string, string, []byte, string, string, string, apiResponse) error {
	return func(method, path string, body []byte, tag, key, auth string, r apiResponse) error {
		if r.code == 0 {
			return nil
		}
		p, e := observeProject(b.o.Campaign.Guard.RunID, method, path, auth, r)
		if p == nil && e == nil {
			p, e = observeAPI(b.o.Campaign.Guard.RunID, method, path, body, tag, key, auth, r)
		}
		if e != nil || p == nil {
			return e
		}
		return emit(CampaignEvent{Type: "api", API: p})
	}
}

// observeProject records the identity, the deletion and the absence of a project.
func observeProject(run, method, path, auth string, r apiResponse) (*APIProof, error) {
	slug, ok := strings.CutPrefix(path, "/api/v1/projects/")
	action := map[string]string{"GET": "project_read", "DELETE": "project_delete"}[method]
	if !ok || action == "" || strings.ContainsAny(slug, "/?") {
		return nil, nil
	}
	p := &APIProof{Schema: semanticVersion, Action: action, Name: slug, Method: method, Auth: auth, Request: hashLab(nil), HTTP: r.code, LatencyNS: r.latency, HistoryCount: -1}
	if action == "project_read" && r.code == 200 {
		var v struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		}
		if selected(r.body, &v) != nil || v.Slug != slug || !uuidText.MatchString(v.ID) {
			return nil, errors.New("observation_invalid")
		}
		p.Target = v.ID
	}
	if !validAPIProof(*p, run) {
		return nil, errors.New("observation_invalid")
	}
	return p, nil
}
func observeAPI(run, method, path string, body []byte, tag, key, auth string, r apiResponse) (*APIProof, error) {
	base, query, _ := strings.Cut(path, "?")
	if !strings.HasPrefix(base, "/api/v1/apps") {
		return nil, nil
	}
	parts := strings.Split(strings.TrimPrefix(base, "/api/v1/apps"), "/")
	name := ""
	action := ""
	if base == "/api/v1/apps" && method == "POST" {
		var request struct {
			Name string `json:"name"`
		}
		if selected(body, &request) != nil {
			return nil, errors.New("observation_invalid")
		}
		name = request.Name
		action = "create"
	} else {
		if len(parts) < 2 {
			return nil, nil
		}
		name = parts[1]
		if len(parts) == 2 {
			action = map[string]string{"GET": "read", "PATCH": "update", "DELETE": "delete"}[method]
		}
		if len(parts) == 3 {
			action = parts[2]
			if action == "deployments" {
				action = "history"
			}
		}
		if len(parts) == 4 && parts[2] == "deployments" {
			action = "deployment"
		}
		if len(parts) == 5 && parts[2] == "deployments" && parts[4] == "rollback" {
			action = "rollback"
		}
	}
	if !controllerOwnedName(name, run) {
		return nil, errors.New("observation_scope")
	}
	switch action {
	case "create", "read", "update", "delete", "scale", "start", "stop", "deploy", "rollback", "history", "deployment":
	default:
		return nil, nil
	}
	if query != "" && !(action == "history" && query == "limit=100") {
		return nil, errors.New("observation_invalid")
	}
	before, e := parseTag(tag)
	if e != nil {
		return nil, e
	}
	after, e := parseTag(r.header.Get("ETag"))
	if e != nil {
		return nil, e
	}
	p := &APIProof{Schema: semanticVersion, Action: action, Name: name, Method: method, Auth: auth, Request: hashLab(body), IfMatch: before, ETag: after, HTTP: r.code, LatencyNS: r.latency, HistoryCount: -1}
	if action == "rollback" || action == "deployment" {
		p.Target = parts[3]
	}
	if key != "" {
		if !regexp.MustCompile(`^genesis-(?:[a-f0-9]{32}|replay-[a-f0-9]{24})$`).MatchString(key) {
			return nil, errors.New("observation_invalid")
		}
		p.Key = hashLab([]byte(key))
	}
	if action == "deploy" || action == "create" {
		var request struct {
			Image string `json:"image"`
		}
		if selected(body, &request) != nil {
			return nil, errors.New("observation_invalid")
		}
		p.Image = imageDigest(request.Image)
	}
	if r.code == 200 || r.code == 201 {
		switch action {
		case "read", "create":
			var a replayApp
			if selected(r.body, &a) != nil {
				return nil, errors.New("observation_invalid")
			}
			v := appProof(a)
			p.App = &v
		case "deployment":
			d, e := deploymentProof(r.body)
			if e != nil {
				return nil, e
			}
			p.Deployment = &d
		case "history":
			var page struct {
				Deployments []json.RawMessage `json:"deployments"`
				Limit       int               `json:"limit"`
				Next        json.RawMessage   `json:"next_cursor"`
			}
			if rawProofJSON(r.body, &page) != nil || page.Deployments == nil || page.Limit != 100 || !bytes.Equal(bytes.TrimSpace(page.Next), []byte("null")) {
				return nil, errors.New("observation_invalid")
			}
			p.HistoryCount = len(page.Deployments)
			if p.HistoryCount > 100 {
				return nil, errors.New("observation_invalid")
			}
			for _, raw := range page.Deployments {
				d, e := deploymentProof(raw)
				if e != nil {
					return nil, e
				}
				p.History = append(p.History, d)
			}
		}
	}
	if r.code == 202 && (action == "deploy" || action == "rollback") {
		var a acceptance
		if selected(r.body, &a) != nil {
			return nil, errors.New("observation_invalid")
		}
		p.Ack = &a
	}
	if r.code == 202 && action == "update" {
		var a replayApp
		if selected(r.body, &a) != nil {
			return nil, errors.New("observation_invalid")
		}
		v := appProof(a)
		p.App = &v
		p.OperationGeneration = a.DesiredGeneration
	}
	if r.code == 202 && (action == "scale" || action == "start" || action == "stop") {
		var a struct {
			Operation  string `json:"operation"`
			Resource   string `json:"resource"`
			Status     string `json:"status"`
			Generation int64  `json:"generation"`
		}
		if selected(r.body, &a) != nil || a.Operation != action || a.Resource != name || a.Status != "accepted" || a.Generation < 1 {
			return nil, errors.New("observation_invalid")
		}
		p.OperationGeneration = a.Generation
	}
	if !validAPIProof(*p, run) {
		return nil, errors.New("observation_invalid")
	}
	return p, nil
}
func validAPIProof(p APIProof, run string) bool {
	method := map[string]string{"create": "POST", "read": "GET", "update": "PATCH", "delete": "DELETE", "scale": "POST", "start": "POST", "stop": "POST", "deploy": "POST", "rollback": "POST", "history": "GET", "deployment": "GET", "project_read": "GET", "project_delete": "DELETE"}[p.Action]
	if method == "" || p.Method != method {
		return false
	}
	if p.OperationGeneration < 0 || (p.Target != "" && !uuidText.MatchString(p.Target)) {
		return false
	}
	if p.Schema != semanticVersion || !controllerOwnedName(p.Name, run) || p.HTTP < 100 || p.HTTP > 599 || p.LatencyNS < 0 || !digest.MatchString(p.Request) || (p.Auth != "primary" && p.Auth != "replacement") || (p.Key != "" && !digest.MatchString(p.Key)) {
		return false
	}
	for _, t := range []TagProof{p.IfMatch, p.ETag} {
		if t.ID == "" {
			if t.Generation != 0 {
				return false
			}
		} else if !uuidText.MatchString(t.ID) || t.Generation < 1 {
			return false
		}
	}
	switch p.Action {
	case "create", "read", "update", "delete", "scale", "start", "stop", "deploy", "rollback", "history", "deployment":
	case "project_read", "project_delete":
		return p.App == nil && p.Ack == nil && p.Deployment == nil && p.History == nil && p.HistoryCount == -1 && p.OperationGeneration == 0 && p.Key == "" && p.Image == "" && p.IfMatch == (TagProof{}) && p.ETag == (TagProof{}) && (p.Target != "") == (p.Action == "project_read" && p.HTTP == 200)
	default:
		return false
	}
	if p.App != nil {
		a := p.App
		switch a.State {
		case "pending", "ready", "reconciling", "running", "stopped", "degraded", "failed", "deleting":
		default:
			return false
		}
		if a.RunState != "running" && a.RunState != "stopped" {
			return false
		}
		if !uuidText.MatchString(a.ID) || !uuidText.MatchString(a.Project) || a.Name != p.Name || a.Generation < 1 || a.Observed < 0 || a.Observed > a.Generation || a.Replicas < 0 || a.Replicas > 2 || !digest.MatchString(a.Image) || (a.ObservedImage != "" && !digest.MatchString(a.ObservedImage)) {
			return false
		}
		if p.ETag != (TagProof{a.ID, a.Generation}) {
			return false
		}
	}
	if p.Ack != nil {
		a := p.Ack
		if !uuidText.MatchString(a.ID) || a.Application != p.Name || a.Generation < 1 || a.Status != "accepted" {
			return false
		}
		if p.ETag.ID != p.IfMatch.ID || p.ETag.Generation != a.Generation || a.Generation != p.IfMatch.Generation+1 {
			return false
		}
	}
	if p.HTTP == 202 {
		if p.Action == "update" && p.App == nil {
			return false
		}
		if (p.Action == "deploy" || p.Action == "rollback") && (p.Ack == nil || p.Key == "") {
			return false
		}
		if p.Action == "scale" || p.Action == "update" || p.Action == "start" || p.Action == "stop" {
			if p.OperationGeneration < 1 || p.ETag.ID != p.IfMatch.ID || p.ETag.Generation != p.OperationGeneration {
				return false
			}
		}
	}
	if (p.HTTP == 200 && p.Action == "read" || p.HTTP == 201 && p.Action == "create") && p.App == nil {
		return false
	}
	if p.HTTP == 200 && p.Action == "deployment" && (p.Deployment == nil || p.Deployment.ID != p.Target) {
		return false
	}
	all := append([]DeploymentProof(nil), p.History...)
	if p.Deployment != nil {
		all = append(all, *p.Deployment)
	}
	for _, d := range all {
		if !uuidText.MatchString(d.ID) || d.Generation < 1 || !digest.MatchString(d.Image) || !digest.MatchString(d.Record) || (d.Resolved != "" && !digest.MatchString(d.Resolved)) || (d.Rollback != "" && !uuidText.MatchString(d.Rollback)) {
			return false
		}
		switch d.Status {
		case "pending", "building", "in_progress", "applying", "succeeded", "failed", "superseded", "success":
		default:
			return false
		}
	}
	return p.HistoryCount >= -1 && p.HistoryCount <= 100 && (p.HistoryCount < 0 && len(p.History) == 0 || p.HistoryCount == len(p.History))
}
