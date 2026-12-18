package genesis

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPatchProofUsesActualApplicationResponseAndBoundETag(t *testing.T) {
	g := testLabGuard(t)
	name := g.RunID + "-h2"
	a := replayApp{ID: fixtureUUID, ProjectID: deploymentUUID, Name: name, DesiredGeneration: 2, ObservedGeneration: 1, Replicas: 1, Image: g.FixtureA, ObservedState: "running", DesiredRunState: "running"}
	raw, _ := json.Marshal(a)
	r := apiResponse{code: 202, body: raw, header: http.Header{"Etag": []string{`"app:` + fixtureUUID + `:2"`}}}
	p, e := observeAPI(g.RunID, "PATCH", "/api/v1/apps/"+name, []byte(`{"env_vars":{"x":"y"}}`), `"app:`+fixtureUUID+`:1"`, "", "primary", r)
	if e != nil || p.App == nil || p.App.ID != fixtureUUID || p.OperationGeneration != 2 {
		t.Fatal("actual PATCH response rejected", e)
	}
	for _, bad := range []apiResponse{
		{code: 202, header: r.header, body: []byte(`{"operation":"update","resource":"` + name + `","status":"accepted","generation":2}`)},
		{code: 202, header: http.Header{"Etag": []string{`"app:` + deploymentUUID + `:2"`}}, body: raw},
		{code: 202, header: http.Header{"Etag": []string{`"app:` + fixtureUUID + `:3"`}}, body: raw},
	} {
		if _, e := observeAPI(g.RunID, "PATCH", "/api/v1/apps/"+name, nil, `"app:`+fixtureUUID+`:1"`, "", "primary", bad); e == nil {
			t.Fatal("wrong PATCH response accepted")
		}
	}
}

func TestTruncatedEOFOnlyCountsForActualChunkedFraming(t *testing.T) {
	chunked := &http.Response{TransferEncoding: []string{"chunked"}, ContentLength: -1}
	if sseReadEnd(io.ErrUnexpectedEOF, chunked) != "remote_truncated" {
		t.Fatal("actual chunk truncation rejected")
	}
	for _, r := range []*http.Response{nil, {ContentLength: 20}, {ContentLength: -1}, {TransferEncoding: []string{"chunked"}, ContentLength: 20}} {
		if sseReadEnd(io.ErrUnexpectedEOF, r) != "read_error" {
			t.Fatal("non-chunked transport error accepted")
		}
	}
}
func TestCleanupRequiresTheAbsenceOfEveryProject(t *testing.T) {
	const run = "genesis-aaaaaaaaaaaaaaaa"
	slug := run + "-p0"
	project := func(action string, code int, id string) CampaignEvent {
		return CampaignEvent{API: &APIProof{Action: action, Name: slug, HTTP: code, Target: id}}
	}
	live := func(kind, id string) CampaignEvent {
		return CampaignEvent{Live: &LiveEvent{Kind: kind, Application: slug, AppID: id}}
	}
	read, del := "project_read", "project_delete"
	intent, created := live("intent", ""), live("created", deploymentUUID)
	present, accepted, gone := project(read, 200, deploymentUUID), project(del, 202, ""), project(read, 404, "")
	for _, tc := range []struct {
		name    string
		steps   []CampaignEvent
		early   bool
		want    bool
		missing bool
	}{
		{name: "project_not_recorded", steps: []CampaignEvent{intent, created, present, accepted, gone}, missing: true},
		{name: "workload_elsewhere", steps: []CampaignEvent{intent, created, present, accepted, gone}},
		{name: "complete", steps: []CampaignEvent{intent, created, present, accepted, gone}, want: true},
		{name: "readable_while_deleting", steps: []CampaignEvent{intent, created, present, accepted, present, present, gone}, want: true},
		{name: "nothing_recorded"},
		{name: "earlier_transcript", early: true, want: true},
		{name: "unanswered_create", steps: []CampaignEvent{intent, present, accepted, gone}},
		{name: "no_deletion", steps: []CampaignEvent{intent, created, present, gone}},
		{name: "unverified_deletion", steps: []CampaignEvent{intent, created, accepted, gone}},
		{name: "no_absence", steps: []CampaignEvent{intent, created, present, accepted}},
		{name: "another_project", steps: []CampaignEvent{intent, created, project(read, 200, fixtureUUID), accepted, gone}},
		{name: "replaced_while_deleting", steps: []CampaignEvent{intent, created, present, accepted, project(read, 200, fixtureUUID), gone}},
		{name: "seen_again", steps: []CampaignEvent{intent, created, present, accepted, gone, present}},
	} {
		c := cleanupFacts{}
		at := projectProofRequired
		if tc.early {
			at = at.Add(-time.Second)
		}
		c.lab(&LabReceipt{Observation: LabObservation{ObservedUTC: at.Format(time.RFC3339Nano)}}, run)
		// The replay case uses the built-in root project, which always stays.
		c.api(&APIProof{Action: "read", Name: run + "-replay", HTTP: 200, App: &AppProof{ID: fixtureUUID, Project: "80000000-0000-4000-8000-000000000001", Generation: 1, State: "running"}})
		for n := range 4 {
			if tc.missing && n == 3 {
				break
			}
			slug, steps := fmt.Sprintf("%s-p%d", run, n), tc.steps
			if n > 0 { // the other projects are complete
				steps = []CampaignEvent{intent, created, present, accepted, gone}
			}
			owner := deploymentUUID
			if tc.name == "workload_elsewhere" {
				owner = fixtureUUID
			}
			c.live(&LiveEvent{Kind: "intent", Application: slug + "a0"}, run)
			for i, e := range steps {
				if e.Live != nil {
					live := *e.Live
					live.Application = slug
					c.live(&live, run)
				}
				if i == 1 {
					c.api(&APIProof{Action: "read", Name: slug + "a0", HTTP: 200, App: &AppProof{ID: fixtureUUID, Project: owner, Generation: 1, State: "running"}})
				}
				if e.API != nil {
					proof := *e.API
					proof.Name = slug
					c.api(&proof)
				}
			}
		}
		if c.projectsGone() != tc.want {
			t.Error(tc.name)
		}
	}
}
func TestCleanupMustUseLatestCASGenerationAndNotStalePresence(t *testing.T) {
	g := testLabGuard(t)
	name := g.RunID + "-marker"
	c := cleanupFacts{}
	c.remember(name, fixtureUUID, 3)
	del := &APIProof{Name: name, Action: "delete", HTTP: 202, IfMatch: TagProof{fixtureUUID, 2}}
	c.api(del)
	if c.apps[name+"|"+fixtureUUID].Deleted {
		t.Fatal("stale deletion accepted")
	}
	del.IfMatch.Generation = 3
	c.api(del)
	c.api(&APIProof{Name: name, Action: "read", HTTP: 200, App: &AppProof{ID: fixtureUUID, Generation: 4, State: "deleting"}})
	c.api(&APIProof{Name: name, Action: "read", HTTP: 404})
	r := &LabReceipt{Action: LabAbsent, Target: &LabTarget{Name: name, ID: fixtureUUID, Generation: 2}, Observation: LabObservation{Absent: true}}
	c.lab(r, g.RunID)
	if c.apps[name+"|"+fixtureUUID].Absent {
		t.Fatal("wrong-generation absence accepted")
	}
	r.Target.Generation = 3
	c.lab(r, g.RunID)
	if !c.apps[name+"|"+fixtureUUID].Absent {
		t.Fatal("matching CAS absence rejected")
	}
	c.api(&APIProof{Name: name, Action: "read", HTTP: 200, App: &AppProof{ID: fixtureUUID, Generation: 3, State: "running"}})
	f := c.apps[name+"|"+fixtureUUID]
	if f.Deleted || f.Missing || f.Absent {
		t.Fatal("re-observed presence kept stale completion")
	}
	c.api(del)
	c.api(&APIProof{Name: name, Action: "read", HTTP: 200, App: &AppProof{ID: fixtureUUID, Generation: 4, State: "running"}})
	if c.apps[name+"|"+fixtureUUID].Deleted {
		t.Fatal("newer live generation retained earlier deletion")
	}
}

func TestProofAssetsRejectReadableAndHardlinkedFilesOnReuseAndRead(t *testing.T) {
	for _, mode := range []string{"readable", "hardlink"} {
		t.Run(mode, func(t *testing.T) {
			dir, e := filepath.EvalSymlinks(t.TempDir())
			if e != nil {
				t.Fatal(e)
			}
			os.Chmod(dir, 0700)
			source := filepath.Join(dir, "input")
			os.WriteFile(source, []byte("private synthetic evidence"), 0600)
			a, e := StageProofAsset(source, dir)
			if e != nil {
				t.Fatal(e)
			}
			blob := filepath.Join(dir, "sha256-"+strings.TrimPrefix(a.Digest, "sha256:"))
			if mode == "readable" {
				e = os.Chmod(blob, 0644)
			} else {
				e = os.Link(blob, filepath.Join(dir, "other-link"))
			}
			if e != nil {
				t.Fatal(e)
			}
			if _, e = StageProofAsset(source, dir); e == nil {
				t.Fatal("unsafe existing evidence reused")
			}
			root, e := os.OpenRoot(dir)
			if e != nil {
				t.Fatal(e)
			}
			defer root.Close()
			p := &proofFiles{root: root, seen: map[string]int64{}}
			if p.hash(a) == nil {
				t.Fatal("unsafe hash input accepted")
			}
			if _, e = p.read(a, 1024); e == nil {
				t.Fatal("unsafe report input accepted")
			}
		})
	}
}

func TestProbeProofCannotInventHealthyStatusesOrCandidateVersion(t *testing.T) {
	b := ExpectedBuild{Version: "v0.1.0-rc.1", Commit: strings.Repeat("a", 40), BuildDate: "2026-12-04T00:00:00Z"}
	base := ProbeProof{Schema: semanticVersion, Origin: "direct", Probe: VersionProbe, HTTP: 200, Status: Healthy, Build: &b}
	if !validProbeProof(base) {
		t.Fatal("valid version rejected")
	}
	for _, edit := range []func(*ProbeProof){func(p *ProbeProof) { p.HTTP = 0 }, func(p *ProbeProof) { p.HTTP = 503 }, func(p *ProbeProof) { p.Build = nil }, func(p *ProbeProof) { p.Probe = LiveProbe }, func(p *ProbeProof) { p.Reason = "docker_unavailable" }} {
		p := base
		edit(&p)
		if validProbeProof(p) {
			t.Fatal("contradictory probe accepted")
		}
	}
	g, a, w := nativeTestGuard(t)
	s := &semanticModel{g: g, id: ObserverPath, agent: a, witness: w, collector: testDigest("agent"), watchdog: testDigest("watchdog")}
	s.addLab(s.lab(LabIdentity, "", "", 0, ""))
	s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "observed", Probe: LiveProbe, HTTP: 0, Status: Unavailable}})
	for _, id := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
		p := &ProbeProof{Schema: semanticVersion, Origin: "direct", Probe: id, HTTP: 200, Status: Healthy}
		if id == VersionProbe {
			p.Build = &b
		}
		s.add(CampaignEvent{Type: "probe", Probe: p})
	}
	s.addLab(s.lab(LabIdentity, "", "", 0, ""))
	s.add(CampaignEvent{Type: "probe", Probe: &ProbeProof{Schema: semanticVersion, Origin: "observed", Probe: LiveProbe, HTTP: 200, Status: Healthy}})
	s.addLab(s.lab(LabIdentity, "", "", 0, ""))
	if e := verifyCaseSemantics(g, ObserverPath, s.e, s.collector, s.watchdog, b); e != nil {
		t.Fatal(e)
	}
	wrong := b
	wrong.Version = "v0.1.0-rc.2"
	if verifyCaseSemantics(g, ObserverPath, s.e, s.collector, s.watchdog, wrong) == nil {
		t.Fatal("wrong healthy candidate accepted")
	}
	for i, e := range s.e {
		if e.Probe != nil && e.Probe.Probe == ReadyProbe {
			s.e[i].Probe.Probe = directCanary
			break
		}
	}
	if verifyCaseSemantics(g, ObserverPath, s.e, s.collector, s.watchdog, b) == nil {
		t.Fatal("arbitrary three probes accepted")
	}
}

func TestShutdownTruncatedChunkRequiresRemoteTerminationInsideSignedCleanStop(t *testing.T) {
	g := testLabGuard(t)
	stop := &LabReceipt{Action: LabControlTerm, Observation: LabObservation{ControlProcess: testDigest("old"), ControlSignalUTC: semanticTestTime(3), ControlStoppedUTC: semanticTestTime(7), ControlStopped: true, ControlExitKnown: true, ControlExitCode: 0}}
	for _, reason := range []string{"eof", "remote_truncated"} {
		f := caseFacts{g: g, id: Shutdown, lab: []*LabReceipt{stop, {Action: LabIdentity, Observation: LabObservation{ControlProcess: testDigest("new"), ObservedUTC: semanticTestTime(10)}}}}
		add := func(e CampaignEvent) {
			e.ElapsedNS = int64(len(f.events)+1) * int64(time.Second)
			if e.SSE != nil && e.SSE.Stage == "end" {
				e.SSE.UTC = semanticTestTime(len(f.events) + 1)
			}
			f.events = append(f.events, e)
		}
		for _, id := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
			add(CampaignEvent{SSE: &SSEProof{Schema: semanticVersion, Stage: "admitted", Stream: id, App: fixtureUUID, HTTP: 200, Reason: "frame"}})
		}
		add(CampaignEvent{Type: "fault_intent"})
		for _, id := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
			add(CampaignEvent{SSE: &SSEProof{Schema: semanticVersion, Stage: "end", Stream: id, App: fixtureUUID, HTTP: 0, Reason: reason}})
			add(CampaignEvent{SSE: &SSEProof{Schema: semanticVersion, Stage: "closed", Stream: id, App: fixtureUUID, HTTP: 0, Reason: "cancelled"}})
		}
		if e := f.streams(true); e != nil {
			t.Fatal(reason, e)
		}
		originalEvents := f.events
		duplicate := originalEvents[3]
		f.events = append(append(append([]CampaignEvent{}, originalEvents[:4]...), duplicate), originalEvents[4:]...)
		for n := range f.events {
			f.events[n].ElapsedNS = int64(n+1) * int64(time.Second)
		}
		if f.streams(true) == nil {
			t.Fatal("duplicate terminal overwrote prior drain state")
		}
		f.events = originalEvents
		oldApp := f.events[3].SSE.App
		f.events[3].SSE.App = deploymentUUID
		if f.streams(true) == nil {
			t.Fatal("end from another admitted app accepted")
		}
		f.events[3].SSE.App = oldApp
		for _, at := range []string{semanticTestTime(2), semanticTestTime(11)} {
			old := f.events[3].SSE.UTC
			f.events[3].SSE.UTC = at
			if f.streams(true) == nil {
				t.Fatal("end outside actual signed signal/replacement interval accepted")
			}
			f.events[3].SSE.UTC = old
		}
		for _, bad := range []string{"cancelled", "read_error", "malformed"} {
			original := f.events[3].SSE.Reason
			f.events[3].SSE.Reason = bad
			if f.streams(true) == nil {
				t.Fatal("non-remote drain accepted")
			}
			f.events[3].SSE.Reason = original
		}
		f.events[2].Type = "sample"
		if f.streams(true) == nil {
			t.Fatal("missing signal interval accepted")
		}
	}
}

func TestOldTagRejectionMustFollowRecreationAndThenReadUnchangedReplacement(t *testing.T) {
	g, a, w := nativeTestGuard(t)
	s := semanticCaseFixture(g, a, w, Concurrency, testDigest("agent"), testDigest("watchdog"), ExpectedBuild{})
	if e := s.verify(); e != nil {
		t.Fatal(e)
	}
	for i, e := range s.e {
		if e.API != nil && e.API.Action == "create" && e.API.App != nil && e.API.App.ID == deploymentUUID {
			for j := i + 1; j < len(s.e); j++ {
				if p := s.e[j].API; p != nil && p.Name == g.RunID+"-h2" && p.HTTP == 412 {
					// All original-tag rejections now precede recreation. A
					// replacement GET alone must not rescue this evidence.
					s.e[i], s.e[j] = s.e[j], s.e[i]
					for k := range s.e {
						s.e[k].ElapsedNS = int64(k+1) * int64(time.Second)
					}
					if s.verify() == nil {
						t.Fatal("pre-recreation rejection counted as incarnation proof")
					}
					return
				}
			}
		}
	}
	t.Fatal("missing protocol fixture")
}
