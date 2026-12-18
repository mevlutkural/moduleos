package genesis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"
)

func liveKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", liveInvalid("collector")
	}
	return "genesis-" + hex.EncodeToString(b[:]), nil
}
func (c *liveCases) command(ctx context.Context, path string, payload []byte, tag, key string) (apiResponse, error) {
	return (&replayAPI{base: c.o.APIBase, key: c.o.APIKey.value, client: c.http.client, timeout: 5 * time.Second, observe: c.http.observe, authClass: c.http.authClass(c.o.APIKey)}).call(ctx, "POST", path, payload, tag, key, true)
}
func (c *liveCases) accept(ctx context.Context, a replayApp, image, key, tag, rollback string) (acceptance, error) {
	path := "/api/v1/apps/" + a.Name + "/deploy"
	data, _ := json.Marshal(struct {
		Image string `json:"image"`
	}{image})
	if rollback != "" {
		path = "/api/v1/apps/" + a.Name + "/deployments/" + rollback + "/rollback"
		data = nil
	}
	r, err := c.command(ctx, path, data, tag, key)
	var ack acceptance
	if err != nil {
		return ack, liveInvalid("collector")
	}
	if r.code != 202 || strict(r.body, &ack) != nil || !uuidText.MatchString(ack.ID) || ack.Application != a.Name || ack.Generation != a.DesiredGeneration+1 || ack.Status != "accepted" || len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != fmt.Sprintf(`"app:%s:%d"`, a.ID, ack.Generation) || len(r.header.Values("Location")) != 1 || r.header.Get("Location") != "/api/v1/apps/"+a.Name+"/deployments/"+ack.ID {
		return ack, liveFail("api_identity")
	}
	return ack, nil
}
func (c *liveCases) history(ctx context.Context, name string) ([]historyEntry, error) {
	r, err := (&replayAPI{base: c.o.APIBase, key: c.o.APIKey.value, client: c.http.client, timeout: 5 * time.Second, observe: c.http.observe, authClass: c.http.authClass(c.o.APIKey)}).history(ctx, "/api/v1/apps/"+name)
	if err != nil {
		return nil, liveInvalid("collector")
	}
	return r, nil
}
func (c *liveCases) terminal(ctx context.Context, a replayApp, ack acceptance, image string) (replayApp, LabReceipt, error) {
	ctx, stop := context.WithTimeout(ctx, 300*time.Second)
	defer stop()
	a.DesiredGeneration = ack.Generation
	a.Image = image
	err := c.wait(ctx, 300*time.Second, func(ctx context.Context) (bool, error) {
		r, err := c.http.call(ctx, "GET", "/api/v1/apps/"+a.Name+"/deployments/"+ack.ID, nil, "", true)
		if err != nil {
			return false, liveInvalid("collector")
		}
		var d historyEntry
		if r.code != 200 || selected(r.body, &d) != nil || d.ID != ack.ID || d.Generation != ack.Generation || imageDigest(d.Image) != imageDigest(image) {
			return false, liveFail("api_identity")
		}
		if d.Status == "failed" || d.Status == "superseded" {
			return false, liveFail("runtime_identity")
		}
		if d.Status != "succeeded" && d.Status != "success" {
			return false, nil
		}
		if imageDigest(d.Resolved) != imageDigest(image) {
			return false, liveFail("runtime_identity")
		}
		return true, nil
	})
	if err != nil {
		return a, LabReceipt{}, err
	}
	return c.converged(ctx, a, image)
}
func (c *liveCases) markerRead(ctx context.Context, a replayApp, image, stage string, check CheckID) error {
	proof, err := c.labDo(ctx, LabRequest{Action: LabMarkerRead, Application: a.Name, AppID: a.ID, Generation: a.DesiredGeneration, Replicas: 1, Image: image})
	if err != nil {
		return err
	}
	if proof.Observation.Mount != hashLab([]byte(filepath.Join(c.o.Guard.AppRoot, c.o.Guard.RunID, "marker"))) || proof.Observation.Marker != c.seedHash || proof.Observation.MarkerBytes != len(markerContent(c.o.Guard.RunID)) {
		return liveFail("marker")
	}
	c.checks = append(c.checks, check)
	return c.event(stage, Pass, "ok", 200, a, "", &proof)
}
func (c *liveCases) deployAndRollback(ctx context.Context) error {
	a, tag, err := c.http.app(ctx, c.marker.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if a.ID != c.marker.ID {
		return liveFail("api_identity")
	}
	keyA, err := liveKey()
	if err != nil {
		return err
	}
	ackA, err := c.accept(ctx, a, c.o.Guard.FixtureA, keyA, tag, "")
	if err != nil {
		return err
	}
	a, proofA, err := c.terminal(ctx, a, ackA, c.o.Guard.FixtureA)
	if err != nil {
		return err
	}
	if err = c.event("deploy_a", Pass, "ok", 202, a, ackA.ID, &proofA); err != nil {
		return err
	}
	a, originalTag, err := c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	keyB, err := liveKey()
	if err != nil {
		return err
	}
	ackB, err := c.accept(ctx, a, c.o.Guard.FixtureB, keyB, originalTag, "")
	if err != nil {
		return err
	}
	body, _ := json.Marshal(struct {
		Image string `json:"image"`
	}{c.o.Guard.FixtureB})
	r, err := c.command(ctx, "/api/v1/apps/"+a.Name+"/deploy", body, originalTag, keyB)
	var replay acceptance
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 202 || strict(r.body, &replay) != nil || replay != ackB || len(r.header.Values("ETag")) != 1 || r.header.Get("ETag") != fmt.Sprintf(`"app:%s:%d"`, a.ID, ackB.Generation) || len(r.header.Values("Location")) != 1 || r.header.Get("Location") != "/api/v1/apps/"+a.Name+"/deployments/"+ackB.ID {
		return liveFail("effect_count")
	}
	if err = c.event("replay", Pass, "ok", 202, a, ackB.ID, nil); err != nil {
		return err
	}
	a, proofB, err := c.terminal(ctx, a, ackB, c.o.Guard.FixtureB)
	if err != nil {
		return err
	}
	if proofA.Observation.Task == proofB.Observation.Task {
		return liveFail("runtime_identity")
	}
	history, err := c.history(ctx, a.Name)
	if err != nil {
		return err
	}
	if len(history) != 2 {
		return liveFail("effect_count")
	}
	seen := map[string]bool{}
	for _, d := range history {
		if d.ID != ackA.ID && d.ID != ackB.ID {
			return liveFail("effect_count")
		}
		seen[d.ID] = true
	}
	if len(seen) != 2 {
		return liveFail("effect_count")
	}
	if err = c.event("deploy_b", Pass, "ok", 202, a, ackB.ID, &proofB); err != nil {
		return err
	}
	if err = c.markerRead(ctx, a, "b", "marker_rollout", MarkerRollout); err != nil {
		return err
	}
	current, tag, err := c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	body, _ = json.Marshal(struct {
		Image string `json:"image"`
	}{c.o.Guard.FixtureA})
	r, err = c.command(ctx, "/api/v1/apps/"+a.Name+"/deploy", body, tag, keyB)
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 409 {
		return liveFail("api_status")
	}
	unchanged, tagAfter, err := c.http.app(ctx, a.Name)
	if err != nil {
		return liveInvalid("collector")
	}
	if unchanged.ID != a.ID || unchanged.DesiredGeneration != a.DesiredGeneration || tagAfter != tag {
		return liveFail("generation")
	}
	if err = c.event("conflicting_key", Pass, "ok", 409, unchanged, ackB.ID, nil); err != nil {
		return err
	}
	keyRollback, err := liveKey()
	if err != nil {
		return err
	}
	ackRollback, err := c.accept(ctx, current, c.o.Guard.FixtureA, keyRollback, tag, ackA.ID)
	if err != nil {
		return err
	}
	a, proof, err := c.terminal(ctx, current, ackRollback, c.o.Guard.FixtureA)
	if err != nil {
		return err
	}
	if proof.Observation.Task == proofB.Observation.Task {
		return liveFail("runtime_identity")
	}
	r, err = c.http.call(ctx, "GET", "/api/v1/apps/"+a.Name+"/deployments/"+ackRollback.ID, nil, "", true)
	var rollback struct {
		Source string `json:"rollback_source_deployment_id"`
	}
	if err != nil {
		return liveInvalid("collector")
	}
	if r.code != 200 || selected(r.body, &rollback) != nil || rollback.Source != ackA.ID {
		return liveFail("api_identity")
	}
	history, err = c.history(ctx, a.Name)
	if err != nil {
		return err
	}
	if len(history) != 3 {
		return liveFail("effect_count")
	}
	seen = map[string]bool{}
	for _, d := range history {
		if seen[d.ID] || (d.ID != ackA.ID && d.ID != ackB.ID && d.ID != ackRollback.ID) {
			return liveFail("effect_count")
		}
		seen[d.ID] = true
	}
	if err = c.event("rollback", Pass, "ok", 202, a, ackRollback.ID, &proof); err != nil {
		return err
	}
	if err = c.markerRead(ctx, a, "a", "marker_rollback", MarkerRollback); err != nil {
		return err
	}
	c.marker = a
	return nil
}

func (c *liveCases) foreignCase(ctx context.Context) error {
	name := c.o.Guard.RunID + "-foreign"
	c.foreignPrepared = true
	created, err := c.labDo(ctx, LabRequest{Action: LabForeignCreate, Application: name})
	if err != nil {
		c.uncertain = true
		return err
	}
	a, _, err := c.create(ctx, name, c.o.Guard.FixtureA, false)
	if err != nil {
		return err
	}
	err = c.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
		r, err := c.http.call(ctx, "GET", "/api/v1/apps/"+name, nil, "", true)
		if err != nil {
			return false, liveInvalid("collector")
		}
		if r.code != 200 {
			return false, liveFail("api_identity")
		}
		return foreignConflict(r.body, a.ID)
	})
	if err != nil {
		return err
	}
	preserved, err := c.labDo(ctx, LabRequest{Action: LabForeignInspect, Application: name})
	if err != nil {
		return err
	}
	if preserved.Observation.Service != created.Observation.Service || preserved.Observation.Spec != created.Observation.Spec {
		return liveFail("runtime_identity")
	}
	if err = c.event("foreign_preserved", Pass, "ok", 200, a, "", &preserved); err != nil {
		return err
	}
	var removal LabReceipt
	err = c.wait(ctx, 120*time.Second, func(ctx context.Context) (bool, error) {
		var err error
		removal, err = c.lab.Do(ctx, LabRequest{Action: LabForeignRemove, Application: name})
		if err != nil {
			if removal.Reason == "not_converged" {
				return false, nil
			}
			return false, liveInvalid("collector")
		}
		if c.checkControl(removal) != nil {
			return false, liveFail("runtime_identity")
		}
		return removal.Observation.Absent, nil
	})
	if err != nil {
		return err
	}
	if err = c.event("foreign_removed", Pass, "ok", 200, a, "", &removal); err != nil {
		return err
	}
	c.foreignPrepared = false
	if _, _, err = c.converged(ctx, a, c.o.Guard.FixtureA); err != nil {
		return err
	}
	return c.delete(ctx, a)
}

func foreignConflict(body []byte, id string) (bool, error) {
	var state struct {
		ID   string          `json:"id"`
		Code json.RawMessage `json:"reconcile_error_code,omitempty"`
	}
	if selected(body, &state) != nil || state.ID != id {
		return false, liveFail("api_identity")
	}
	if len(state.Code) == 0 {
		return false, nil
	}
	var code string
	// Missing is valid while reconciliation is pending; explicit null, wrong
	// types and malformed JSON are not a witnessed ownership conflict.
	if state.Code[0] != '"' || json.Unmarshal(state.Code, &code) != nil {
		return false, liveFail("api_identity")
	}
	return code == "ownership_conflict", nil
}
