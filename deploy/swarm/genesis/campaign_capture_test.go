package genesis

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Skip the preceding minute only in the scheduler's test clock, then use real
// monotonic completion time. Missing old slots stay gaps, never successes.
type captureWorkerClock struct {
	started bool
	cancel  context.CancelFunc
}

func (c *captureWorkerClock) now() time.Time {
	if !c.started {
		c.started = true
		return time.Now().Add(-time.Minute)
	}
	return time.Now()
}
func (c *captureWorkerClock) wait(time.Duration) (<-chan time.Time, func()) {
	c.cancel()
	return make(chan time.Time), func() {}
}

type captureWorkerBackend struct {
	*campaignTestBackend
	runtime *campaignRuntime
	lane    ControllerLane
	calls   int
}

func (b *captureWorkerBackend) startCampaign(at time.Time) { b.runtime.startCampaign(at) }
func (b *captureWorkerBackend) sample(ctx context.Context, j controllerJob) []ControllerRow {
	if j.lane == b.lane {
		b.calls++
		return b.runtime.sample(ctx, j)
	}
	return b.campaignTestBackend.sample(ctx, j)
}

// Actual loopback HTTP observations travel through the production runtime,
// sink and the independent reader's sample reducer, not hand-stamped rows.
// This tests the observation contract; it is not a campaign/native proof.
func TestRuntimeObservationLanesRoundTripIndependentSampleReducer(t *testing.T) {
	for _, lane := range []ControllerLane{ReadLane, MutationLane, ProbeLane, ResourceLane, StreamLane} {
		t.Run(string(lane), func(t *testing.T) {
			g, key, _ := nativeTestGuard(t)
			f := &controllerFixtureAPI{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					io.WriteString(w, g.RunID)
					return
				}
				f.handle(w, r)
			}))
			defer server.Close()
			g.Faults.CanaryBase, g.Faults.IngressBase = server.URL, server.URL
			g.Faults.CanaryBody, g.Faults.IngressBody = g.RunID, g.RunID
			o := controllerTestOptions()
			o.BaseURL = server.URL
			h := newHTTPController(o)
			defer h.close()
			if err := h.prepare(context.Background(), g.RunID, func(ControllerRow) error { return nil }); err != nil {
				t.Fatal(err)
			}
			b := &campaignRuntime{o: ControllerOptions{RequestTimeout: time.Second, Campaign: &CampaignInputs{Guard: g}}, http: h}
			slot := time.Minute // nonzero and valid on every scheduled lane
			start := time.Now().Add(-slot)
			b.startCampaign(start)
			canaryProofAt := map[ProbeID]int64{}
			b.setProbeObserver(func(p ProbeProof) error {
				canaryProofAt[p.Probe] = int64(time.Since(b.campaignStart))
				time.Sleep(time.Millisecond)
				return nil
			})
			m := newCampaignMetrics(ControllerFullRehearsal, false)
			m.canaries = true
			m.observe(CampaignEvent{Type: "started"})
			var data bytes.Buffer
			sink := &campaignSink{w: &data, run: g.RunID, start: start, clock: realCampaignClock{}}
			check := func(row ControllerRow) {
				t.Helper()
				if row.Status != "healthy" && row.Status != "mutation_accepted" && row.Status != "resource_sample" && row.Status != "stream_frames" {
					t.Fatal("real observation failed", row.Status)
				}
				if row.Maintenance != nil || row.MaintenanceCapturedNS < int64(slot) {
					t.Fatal("missing own capture or runtime exemption tag", row.Lane, row.Probe)
				}
				if err := sink.emit(CampaignEvent{Type: "sample", ScheduledNS: int64(slot), Sample: &row}); err != nil {
					t.Fatal(err)
				}
			}
			if lane == ResourceLane {
				lab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					var req LabRequest
					json.Unmarshal(body, &req)
					obs := testLabObservation(g)
					obs.Resources = testCampaignResource()
					obs.Resources.Process, obs.Resources.Boot = obs.ControlProcess, obs.Boot
					receipt := LabReceipt{Schema: LabVersion, RunID: g.RunID, Sequence: req.Sequence, Action: req.Action, Request: hashLab(body), Status: "observed", Reason: "ok", Observation: obs}
					receipt.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, canonicalLabReceipt(receipt)))
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(encodeLabEnvelope(strings.Repeat("b", 64), receipt))
				}))
				defer lab.Close()
				var err error
				b.lab, err = NewLabClient(lab.URL, g.RunID, Credential{strings.Repeat("b", 64)})
				if err != nil {
					t.Fatal(err)
				}
				defer b.lab.Close()
				b.lab.expectedAgentPublic = g.Faults.AgentPublic
			}
			if lane == StreamLane {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				seen := false
				h.stream(ctx, h.client, h.apps[0].app.Name, func(row ControllerRow) error {
					if row.Status == "stream_frames" && !seen {
						seen = true
						check(b.annotateTurnoverRow(row)) // actual runtime stream callback
						cancel()
					}
					return nil
				})
				if !seen {
					t.Fatal("stream observation missing")
				}
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				backend := &captureWorkerBackend{campaignTestBackend: &campaignTestBackend{ready: CampaignReadiness{End: "ready"}}, runtime: b, lane: lane}
				runCampaignWorkers(ctx, ControllerOptions{Mode: ControllerFullRehearsal, RequestTimeout: time.Second, Campaign: &CampaignInputs{Guard: g}}, backend, &data, &captureWorkerClock{cancel: cancel}, func(f func()) { f() })
				if backend.calls != 1 {
					t.Fatal("real worker lane did not execute once", backend.calls)
				}
			}
			decoder := json.NewDecoder(&data)
			count := 0
			var prior int64
			for decoder.More() {
				var e CampaignEvent
				if err := decoder.Decode(&e); err != nil {
					t.Fatal(err)
				}
				if e.Type != "sample" || e.Sample == nil || e.Sample.Lane != lane {
					continue
				}
				if e.Sample.Status != "healthy" && e.Sample.Status != "mutation_accepted" && e.Sample.Status != "resource_sample" && e.Sample.Status != "stream_frames" {
					t.Fatal("real worker observation failed", e.Sample.Status)
				}
				if e.Sample.Maintenance != nil {
					t.Fatal("runtime attached an exemption")
				}
				if !validCampaignEvent(e, g.RunID) {
					t.Fatal("wire contract rejected actual runtime row")
				}
				m.observe(e)
				if m.invalid || m.hardFailure {
					t.Fatal("reader rejected healthy runtime observation", lane, e.Sample.Probe)
				}
				if lane == ProbeLane && e.Sample.MaintenanceCapturedNS <= prior {
					t.Fatal("probe reused another completion")
				}
				if at := canaryProofAt[e.Sample.Probe]; at != 0 && e.Sample.MaintenanceCapturedNS > at {
					t.Fatal("canary capture followed evidence side effects")
				}
				prior = e.Sample.MaintenanceCapturedNS
				// Erasing the actual completion must fail the same reader at slot>0.
				bad := newCampaignMetrics(ControllerFullRehearsal, false)
				bad.canaries = true
				bad.observe(CampaignEvent{Type: "started"})
				copy := *e.Sample
				copy.MaintenanceCapturedNS = 0
				e.Sample = &copy
				bad.observe(e)
				if !bad.invalid {
					t.Fatal("missing capture accepted")
				}
				count++
			}
			want := 1
			if lane == ProbeLane {
				want = 5
			}
			if count != want {
				t.Fatal("lane coverage missing", count, want)
			}
		})
	}
}

func TestIndependentReaderRejectsSampleShapedGap(t *testing.T) {
	m, _ := transitionMetrics(t)
	r := ControllerRow{Lane: MutationLane, Status: "schedule_gap", MaintenanceCapturedNS: int64(time.Minute)}
	m.observe(CampaignEvent{Type: "sample", ScheduledNS: int64(time.Minute), ElapsedNS: int64(time.Minute), Sample: &r})
	if !m.invalid || len(m.samples) != 0 {
		t.Fatal("sample-shaped missed slot inflated coverage")
	}
}

func TestLabTruncatedHeadersAndDuplicateContentHeadersFailClosed(t *testing.T) {
	for _, headers := range []string{
		"HTTP/1.1 200 OK\r\nContent-Type: applic",
		"HTTP/1.1 200",
		"duplicate_type",
		"duplicate_encoding",
		"trailer_type",
		"trailer_encoding",
		"trailer_unknown",
		"trailer_unannounced",
		"trailer_nonchunked",
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			response := headers
			if strings.HasPrefix(headers, "duplicate_") || strings.HasPrefix(headers, "trailer_") {
				var req LabRequest
				raw, _ := io.ReadAll(r.Body)
				json.Unmarshal(raw, &req)
				g, _, _ := nativeTestGuard(t)
				receipt := LabReceipt{Schema: LabVersion, RunID: g.RunID, Sequence: req.Sequence, Action: req.Action, Request: hashLab(raw), Status: "observed", Reason: "ok", Observation: testLabObservation(g)}
				body, _ := json.Marshal(encodeLabEnvelope(strings.Repeat("b", 64), receipt))
				extra := "Content-Type: text/plain\r\n"
				if headers == "duplicate_encoding" {
					extra = "Content-Encoding: identity\r\nContent-Encoding: gzip\r\n"
				}
				response = fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n%sContent-Length: %d\r\n\r\n%s", extra, len(body), body)
				if strings.HasPrefix(headers, "trailer_") {
					field, value := "Content-Type", "text/plain"
					if headers == "trailer_encoding" {
						field, value = "Content-Encoding", "gzip"
					}
					if headers == "trailer_unknown" || headers == "trailer_unannounced" {
						field, value = "X-Unexpected-Lab-Field", "unknown"
					}
					response = fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nTrailer: %s\r\n\r\n%x\r\n%s\r\n0\r\n%s: %s\r\n\r\n", field, len(body), body, field, value)
					if headers == "trailer_unannounced" {
						response = strings.Replace(response, "Trailer: "+field+"\r\n", "", 1)
					}
					if headers == "trailer_nonchunked" {
						response = fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nTrailer: X-Unexpected-Lab-Field\r\n\r\n%s", len(body), body)
					}
				}
			}
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			rw.WriteString(response)
			rw.Flush()
		}))
		c, err := NewLabClient(s.URL, "genesis-aaaaaaaaaaaaaaaa", Credential{strings.Repeat("b", 64)})
		if err != nil {
			t.Fatal(err)
		}
		c.readContinuity = true
		r, err := c.Do(context.Background(), LabRequest{Action: LabResources})
		c.Close()
		s.Close()
		if err == nil || err.Error() != "lab_response_invalid" || resourceTemporarilyUnavailable(r, err) {
			t.Fatal("ambiguous response exempted", err)
		}
	}
}

func TestNativeBodyCapturePrecedesReceiptDecodingAndPollPredicate(t *testing.T) {
	g, key, _ := nativeTestGuard(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req NativeRequest
		json.NewDecoder(r.Body).Decode(&req)
		n := signNative(NativeReceipt{Schema: NativeVersion, Run: g.RunID, Operation: req.Operation, Scenario: req.Scenario, Nonce: req.Nonce, Lease: req.Lease, Scope: nativeScope(g), Stage: "restored", Reason: "ok", Restored: true}, key)
		json.NewEncoder(w).Encode(n)
	}))
	defer s.Close()
	n, err := newNativeClient(s.URL, g, Credential{strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	defer n.close()
	b := &campaignRuntime{o: ControllerOptions{Campaign: &CampaignInputs{Guard: g}}, native: n, live: &liveCases{}, campaignStart: time.Now()}
	var stamp, predicateAt int64
	c := campaignNativeCase{b: b, id: SocketLoss, lease: testDigest("lease"), emit: func(e CampaignEvent) error { stamp = e.NativeCapturedNS; return nil }}
	_, err = c.poll(context.Background(), time.Second, func(NativeReceipt) (bool, error) {
		predicateAt = int64(time.Since(b.campaignStart))
		time.Sleep(time.Millisecond)
		return true, nil
	})
	if err != nil || stamp <= 0 || stamp > predicateAt {
		t.Fatal("native response captured after predicate", err, stamp, predicateAt)
	}
	// The capture callback is run even for an invalid receipt, but a failed
	// verification must never emit a native proof or authorize turnover.
	seen := false
	ctx := withObservationCapture(context.Background(), ScenarioLane, func(r ControllerRow) ControllerRow { seen = true; return r })
	n.guard.Faults.AgentPublic = g.Faults.WitnessPublic
	if _, err = n.call(ctx, NativeObserve, SocketLoss, c.lease, nil); err == nil || !seen {
		t.Fatal("capture must precede verification without authorizing failure")
	}
}
