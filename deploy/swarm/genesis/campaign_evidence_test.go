package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Other lanes append events at the same time. The scheduler must continue from
// the recorded time of its own event, as the offline reader does.
func TestCampaignSinkReturnsTheTimeOfItsOwnEvent(t *testing.T) {
	var data bytes.Buffer
	s := campaignSink{w: &data, run: "genesis-aaaaaaaaaaaaaaaa", clock: realCampaignClock{}, start: time.Now(), chunkFirst: 1}
	returned := make(chan int64, 200)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				at, e := s.emitAt(CampaignEvent{Type: "prepared"})
				if e != nil {
					t.Error(e)
				}
				returned <- at
			}
		})
	}
	wg.Wait()
	close(returned)
	recorded := map[int64]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(data.Bytes()), []byte("\n")) {
		var e CampaignEvent
		if decodeLab(line, &e) != nil {
			t.Fatal("fixture")
		}
		recorded[e.ElapsedNS]++
	}
	for at := range returned {
		recorded[at]--
	}
	for at, n := range recorded {
		if n != 0 {
			t.Fatal("returned the time of another event", at, n)
		}
	}
}

func TestCampaignChunkBindsExactLinesAndCasePayloadUsesSameCanonicalForm(t *testing.T) {
	var data bytes.Buffer
	clock := &campaignVirtualClock{at: time.Now()}
	s := campaignSink{w: &data, run: "genesis-aaaaaaaaaaaaaaaa", clock: clock, chunkFirst: 1}
	if s.emit(CampaignEvent{Type: "prepared"}) != nil || s.emit(CampaignEvent{Type: "started"}) != nil {
		t.Fatal("fixture")
	}
	first, e := s.nextChunk()
	if e != nil || first.First != 1 || first.Last != 2 || first.Hash != hashLab(data.Bytes()) {
		t.Fatal("prefix hash mismatch")
	}
	if _, e = s.nextChunk(); e == nil {
		t.Fatal("empty checkpoint")
	}
	n := data.Len()
	if s.emit(CampaignEvent{Type: "cleanup_started"}) != nil {
		t.Fatal("fixture")
	}
	second, e := s.nextChunk()
	if e != nil || second.First != 3 || second.Last != 3 || second.Hash != hashLab(data.Bytes()[n:]) {
		t.Fatal("chunk reset lost evidence")
	}
	a := CampaignEvent{Type: "recovery_verified", Scenario: SocketLoss}
	b := a
	b.ElapsedNS = 42
	b.Sequence = 3
	b.Previous = testDigest("chain")
	if !bytes.Equal(campaignProofPayload(a), campaignProofPayload(b)) {
		t.Fatal("case proof accidentally includes outer timing")
	}
	b.Type = "fault_intent"
	if bytes.Equal(campaignProofPayload(a), campaignProofPayload(b)) {
		t.Fatal("case identity unbound")
	}
}

func TestIntegratedEvidenceFailsClosedOnPartialTamperedAndLegacyRecords(t *testing.T) {
	g, _, _ := nativeTestGuard(t)
	b := newCampaignRuntime(ControllerOptions{Mode: ControllerFullRehearsal, RequestTimeout: time.Second, Campaign: &CampaignInputs{Guard: g}})
	defer b.close()
	var data bytes.Buffer
	clock := &campaignVirtualClock{at: time.Now()}
	s := campaignSink{w: &data, run: g.RunID, clock: clock, chunkFirst: 1}
	m := b.manifest()
	if s.emit(CampaignEvent{Type: "manifest", Manifest: &m}) != nil || s.emit(CampaignEvent{Type: "prepared"}) != nil {
		t.Fatal("fixture")
	}
	for _, input := range []string{"", data.String(), strings.Replace(data.String(), `"prepared"`, `"started"`, 1), data.String() + "\n", `{"kind":"run_started"}`, data.String() + strings.Repeat("x", 65537)} {
		r := VerifyCampaignEvidence(strings.NewReader(input), g, ControllerFullRehearsal)
		if r.Qualification != NotQualified || r.End != "invalid_evidence" || len(r.MissingGates) == 0 {
			t.Fatal("partial evidence qualified")
		}
	}
	r := VerifyCampaignEvidence(nil, g, ControllerCampaign)
	if r.End != "invalid_evidence" {
		t.Fatal("nil source")
	}
}

func TestNativeCanaryFrozenHostBodyStatusRedirectAndProxyPolicy(t *testing.T) {
	for _, mode := range []string{"healthy", "wrong_body", "unavailable", "missing_route", "truncated", "redirect", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			g, _, _ := nativeTestGuard(t)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" || r.Host != "canary.test" || r.Header.Get("Authorization") != "" {
					t.Error("unsafe canary request")
				}
				switch mode {
				case "truncated":
					conn, _, e := w.(http.Hijacker).Hijack()
					if e != nil {
						t.Error(e)
						return
					}
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
					conn.Close()
				case "wrong_body":
					io.WriteString(w, "not-our-app")
				case "unavailable":
					w.WriteHeader(503)
				case "missing_route":
					w.WriteHeader(404)
				case "redirect":
					w.Header().Set("Location", "http://example.invalid/private")
					w.WriteHeader(302)
				case "oversize":
					io.WriteString(w, strings.Repeat("x", 4097))
				default:
					io.WriteString(w, g.RunID)
				}
			}))
			defer s.Close()
			g.Faults.CanaryBase = s.URL
			b := newCampaignRuntime(ControllerOptions{Mode: ControllerFullRehearsal, Campaign: &CampaignInputs{Guard: g}})
			defer b.close()
			r := b.canaryRow(context.Background(), false)
			if !validControllerRow(r) || r.Probe != directCanary {
				t.Fatal("invalid typed canary row")
			}
			if mode == "healthy" && r.Status != "healthy" {
				t.Fatal("healthy canary")
			}
			if mode != "healthy" && r.Status == "healthy" {
				t.Fatal("wrong canary accepted")
			}
			if (mode == "unavailable" || mode == "truncated" || mode == "missing_route") && r.Status == "identity_mismatch" {
				t.Fatal("planned status became false identity proof")
			}
		})
	}
}

func TestNativeSnapshotComparesRealRuntimeSpecNotRedactedEnvironment(t *testing.T) {
	a := nativeAPISnapshot{app: replayApp{ID: fixtureUUID, ProjectID: deploymentUUID, DesiredGeneration: 2}, intent: testDigest("intent"), history: testDigest("history"), runtimeSpec: testDigest("runtime")}
	if !sameSnapshots(map[string]nativeAPISnapshot{"app": a}, map[string]nativeAPISnapshot{"app": a}) {
		t.Fatal("same snapshot")
	}
	for _, edit := range []func(*nativeAPISnapshot){func(x *nativeAPISnapshot) { x.app.ID = deploymentUUID }, func(x *nativeAPISnapshot) { x.app.DesiredGeneration++ }, func(x *nativeAPISnapshot) { x.history = testDigest("changed") }, func(x *nativeAPISnapshot) { x.runtimeSpec = testDigest("secret-env-changed") }, func(x *nativeAPISnapshot) { x.runtimeSpec = "" }} {
		b := a
		edit(&b)
		if sameSnapshots(map[string]nativeAPISnapshot{"app": a}, map[string]nativeAPISnapshot{"app": b}) {
			t.Fatal("changed durable state accepted")
		}
	}
}

func TestCampaignNativeReceiptsHaveNoMetadataSiblingEscape(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	n := signNative(NativeReceipt{Schema: NativeVersion, Run: g.RunID, Operation: NativeObserve, Scenario: SocketLoss, Nonce: strings.Repeat("a", 32), Scope: nativeScope(g), Lease: testDigest("lease"), Stage: "prepared", Reason: "ok"}, key)
	e := CampaignEvent{Type: "native", Scenario: SocketLoss, Native: &n}
	if !validCampaignEvent(e, g.RunID) {
		t.Fatal("valid typed native receipt")
	}
	e.State = &StateReceipt{}
	if validCampaignEvent(e, g.RunID) {
		t.Fatal("nested unrelated state accepted")
	}
	raw, _ := json.Marshal(n)
	if bytes.Contains(raw, []byte(g.StateDir)) || bytes.Contains(raw, []byte(g.EngineID)) || bytes.Contains(raw, []byte(g.Faults.RotationKeyFile)) {
		t.Fatal("private identities leaked")
	}
}
