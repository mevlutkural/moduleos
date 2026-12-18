package genesis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testLabGuard(t *testing.T) LabGuard {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return LabGuard{Schema: LabVersion, RunID: "genesis-aaaaaaaaaaaaaaaa", Platform: LinuxARM64, EngineID: "isolated-engine-00000001", ControlServiceID: strings.Repeat("s", 25), CandidateReference: "fixture/candidate@" + testDigest("candidate"), CandidateConfig: testDigest("candidate-config"), Source: strings.Repeat("a", 40), FixtureA: "fixture/a@" + testDigest("fixture-a"), FixtureB: "fixture/b@" + testDigest("fixture-b"), FixtureConfigA: testDigest("config-a"), FixtureConfigB: testDigest("config-b"), AppRoot: root, StateDir: state, SSEGlobal: 4, SSEPerApp: 2}
}
func testLabObservation(g LabGuard) LabObservation {
	return LabObservation{Configuration: testDigest("test-production-configuration"), Platform: g.Platform, Engine: hashLab([]byte(g.EngineID)), ControlTask: testDigest("control-task"), ControlContainer: testDigest("control-container"), ControlProcess: testDigest("control-process"), Boot: testDigest("boot"), ControlImage: g.CandidateConfig, CandidateManifest: imageDigest(g.CandidateReference), Source: g.Source, SSEGlobal: g.SSEGlobal, SSEPerApp: g.SSEPerApp}
}

type testLabBackend struct {
	g      LabGuard
	calls  atomic.Int64
	reason atomic.Value
}

func (b *testLabBackend) perform(context.Context, LabRequest) (LabObservation, string) {
	b.calls.Add(1)
	reason, _ := b.reason.Load().(string)
	if reason == "" {
		reason = "ok"
	}
	return testLabObservation(b.g), reason
}
func (*testLabBackend) close() error { return nil }

func TestLabBridgeActualHTTPBindingLeaseAndNoRawSecrets(t *testing.T) {
	g := testLabGuard(t)
	journal, err := openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.close()
	backend := &testLabBackend{g: g}
	key := Credential{strings.Repeat("b", 64)}
	server := httptest.NewServer(&LabAgent{guard: g, key: key, backend: backend, journal: journal})
	defer server.Close()
	client, err := NewLabClient(server.URL, g.RunID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	r, err := client.Do(context.Background(), LabRequest{Action: LabIdentity})
	if err != nil || r.Status != "observed" || r.Sequence != 1 || r.Observation.Source != g.Source {
		t.Fatal("bound observation failed", err)
	}
	encoded, _ := json.Marshal(r)
	for _, private := range []string{key.value, g.EngineID, g.ControlServiceID, g.AppRoot, g.StateDir, server.URL, client.session} {
		if bytes.Contains(encoded, []byte(private)) {
			t.Fatal("private bridge data leaked")
		}
	}
	other, err := NewLabClient(server.URL, g.RunID, key)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	refused, err := other.Do(context.Background(), LabRequest{Action: LabIdentity})
	if err == nil || refused.Reason != "lease_conflict" || backend.calls.Load() != 1 {
		t.Fatal("second controller acquired the writer")
	}
	backend.reason.Store("not_converged")
	invalid, err := client.Do(context.Background(), LabRequest{Action: LabIdentity})
	if err == nil || invalid.Reason != "not_converged" {
		t.Fatal("missing observation passed")
	}
	backend.reason.Store("")
	if _, err = client.Do(context.Background(), LabRequest{Action: LabIdentity}); err != nil {
		t.Fatal("completed negative observation poisoned read polling")
	}
}

func TestLabBridgeRejectsUnknownScopeAuthenticationAndTamper(t *testing.T) {
	g := testLabGuard(t)
	journal, err := openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.close()
	backend := &testLabBackend{g: g}
	key := Credential{strings.Repeat("b", 64)}
	server := httptest.NewServer(&LabAgent{guard: g, key: key, backend: backend, journal: journal})
	defer server.Close()
	for _, body := range []string{`{}`, `{"schema":"genesis-lab-v1","action":"shell","command":"private-command"}`, strings.Repeat("x", 8193)} {
		r, _ := http.NewRequest("POST", server.URL+"/v1/execute", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key.value)
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 400 || bytes.Contains(data, []byte("private-command")) {
			t.Fatal("unallowlisted request accepted")
		}
	}
	if backend.calls.Load() != 0 {
		t.Fatal("invalid requests reached host")
	}
	for _, kind := range []string{"mac", "sequence", "subject", "missing"} {
		t.Run(kind, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				var req LabRequest
				_ = json.Unmarshal(data, &req)
				receipt := LabReceipt{Schema: LabVersion, RunID: g.RunID, Sequence: req.Sequence, Action: req.Action, Request: hashLab(data), Status: "observed", Reason: "ok", Observation: testLabObservation(g)}
				if kind == "sequence" {
					receipt.Sequence++
				}
				if kind == "subject" {
					receipt.RunID = "genesis-bbbbbbbbbbbbbbbb"
				}
				envelope := encodeLabEnvelope(key.value, receipt)
				if kind == "mac" {
					envelope.MAC = strings.Repeat("0", 64)
				}
				w.Header().Set("Content-Type", "application/json")
				if kind == "missing" {
					_, _ = io.WriteString(w, `{"receipt":{},"mac":"x"}`)
				} else {
					_ = json.NewEncoder(w).Encode(envelope)
				}
			}))
			defer fake.Close()
			c, _ := NewLabClient(fake.URL, g.RunID, key)
			defer c.Close()
			if _, err := c.Do(context.Background(), LabRequest{Action: LabIdentity}); err == nil {
				t.Fatal("tampered receipt accepted")
			}
			if _, err := c.Do(context.Background(), LabRequest{Action: LabIdentity}); err == nil {
				t.Fatal("uncertain RPC was retried")
			}
		})
	}
}

func TestLabGuardPrivateFilesAndInterruptedJournal(t *testing.T) {
	g := testLabGuard(t)
	data, _ := json.Marshal(g)
	path := filepath.Join(g.StateDir, "guard.json")
	if os.WriteFile(path, data, 0600) != nil {
		t.Fatal("fixture")
	}
	if _, err := LoadLabGuard(path); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%+v", g), g.EngineID) {
		t.Fatal("guard formatting leaked")
	}
	if os.Chmod(path, 0644) != nil {
		t.Fatal("fixture")
	}
	if _, err := LoadLabGuard(path); err == nil {
		t.Fatal("public guard accepted")
	}
	j, err := openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := openLabJournal(g); err == nil {
		second.close()
		t.Fatal("concurrent journal writer")
	}
	req := LabRequest{Schema: LabVersion, RunID: g.RunID, Session: strings.Repeat("c", 32), Sequence: 1, Action: LabIdentity}
	// A stopped writer can leave its staging file behind.
	if os.WriteFile(filepath.Join(g.StateDir, "lease.next"), []byte("{"), 0600) != nil {
		t.Fatal("fixture")
	}
	if j.begin(req, testDigest("request")) != "ok" {
		t.Fatal("first journal commit failed")
	}
	j.close()
	j, err = openLabJournal(g)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	req.Sequence = 2
	if j.begin(req, testDigest("next")) != "sequence_invalid" {
		t.Fatal("interrupted action was silently resumed")
	}
	if _, err := NewLabClient("http://example.com:80", g.RunID, Credential{strings.Repeat("b", 64)}); err == nil {
		t.Fatal("remote bridge accepted")
	}
}

func TestLabCaptureCannotBypassBoundsViaCopy(t *testing.T) {
	var capture labCapture
	_, _ = io.Copy(&capture, strings.NewReader(strings.Repeat("x", 9000)))
	if !capture.overflow || capture.buffer.Len() != 8192 {
		t.Fatal("capture limit bypass")
	}
}
