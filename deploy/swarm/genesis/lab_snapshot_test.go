package genesis

import (
	"context"
	"testing"
)

func TestLabSnapshotRealMobyReadOnlyWithoutDesiredConvergence(t *testing.T) {
	g := testLabGuard(t)
	h, f := newLabEngineFixture(t, g)
	r := LabRequest{Action: LabRuntimeSnapshot, Application: g.RunID + "-registry", AppID: fixtureUUID, Generation: 2, Replicas: 1, Image: "c"}
	if !labReadOnly(r.Action) {
		t.Fatal("snapshot not read-only")
	}
	check := r
	check.Schema = LabVersion
	check.RunID = g.RunID
	check.Session = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	check.Sequence = 1
	if !check.validate(g.RunID) {
		t.Fatal("scoped snapshot rejected")
	}
	check.Application = g.RunID + "-foreign"
	if check.validate(g.RunID) {
		t.Fatal("snapshot scope broadened")
	}
	before, reason := h.perform(context.Background(), r)
	if reason != "ok" || before.Generation != 1 || before.Image != g.FixtureConfigA || !validRuntimeSnapshot(before) {
		t.Fatal("required desired C to converge", reason)
	}
	after, reason := h.perform(context.Background(), r)
	if reason != "ok" || !sameRuntimeSnapshot(before, after) {
		t.Fatal("unchanged snapshot did not match")
	}
	for _, mode := range []string{"owner", "unavailable", "future_generation", "overlap"} {
		f.mode = mode
		if _, reason = h.perform(context.Background(), r); reason == "ok" {
			t.Fatal("invalid snapshot accepted", mode)
		}
	}
	f.mode = "absent"
	if _, reason = h.perform(context.Background(), r); reason == "ok" {
		t.Fatal("unwitnessed service absence accepted")
	}
	h.services[r.AppID] = labAppService
	o, reason := h.perform(context.Background(), r)
	if reason != "ok" || !o.Absent || !sameRuntimeSnapshot(o, o) {
		t.Fatal("definite owned absence refused", reason)
	}
	f.mode = "orphan"
	if _, reason = h.perform(context.Background(), r); reason == "ok" {
		t.Fatal("orphan container ignored")
	}
	if f.mutations != 0 {
		t.Fatal("snapshot mutated Engine")
	}
}

func TestReplayRuntimeSnapshotChangesAndMissingFactsReject(t *testing.T) {
	g := testLabGuard(t)
	h, _ := newLabEngineFixture(t, g)
	o, reason := h.perform(context.Background(), LabRequest{Action: LabRuntimeSnapshot, Application: g.RunID + "-registry", AppID: fixtureUUID, Generation: 2, Replicas: 1, Image: "c"})
	if reason != "ok" {
		t.Fatal(reason)
	}
	for _, change := range []func(*LabObservation){func(o *LabObservation) { o.Service = testDigest("new-service") }, func(o *LabObservation) { o.Spec = testDigest("new-spec") }, func(o *LabObservation) { o.Task = testDigest("new-task") }, func(o *LabObservation) { o.Image = testDigest("new-image") }, func(o *LabObservation) { o.Generation++ }, func(o *LabObservation) { o.Running = 0 }, func(o *LabObservation) { o.Task = "" }, func(o *LabObservation) { o.Absent = true }} {
		other := o
		change(&other)
		if sameRuntimeSnapshot(o, other) {
			t.Fatal("changed/incomplete snapshot accepted")
		}
	}
}
