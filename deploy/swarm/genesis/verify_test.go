package genesis

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func testDigest(s string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s))) }

func fixture(t *testing.T) (Manifest, []Event) {
	t.Helper()
	m := Manifest{Version: Version, RunID: "unit-synthetic-not-a-campaign", Source: strings.Repeat("a", 40),
		TargetPlatform: LinuxAMD64, CandidateManifest: testDigest("candidate"), FixtureA: testDigest("fixture-a"), FixtureB: testDigest("fixture-b"),
		Harness: testDigest("harness"), Rubric: testDigest("rubric"), Environment: testDigest("environment"),
		Workload: testDigest("workload"), StartedUTC: "2026-11-30T00:00:00Z", Seed: 0}
	var events []Event
	add := func(kind Kind, scenario ScenarioID, check CheckID, v Verdict) {
		e := Event{Kind: kind, Scenario: scenario, Check: check, Verdict: v, ElapsedNS: int64(len(events))}
		if kind == Assertion || kind == Injection || kind == Impairment || kind == Restoration || kind == Cleanup {
			e.Evidence = testDigest(fmt.Sprint(kind, scenario, check))
		}
		events = append(events, e)
	}
	add(RunStarted, "", "", "")
	for _, req := range requirements {
		add(ScenarioStarted, req.id, "", "")
		if req.id == LostResponse {
			add(Assertion, req.id, UpstreamAccepted, Pass)
		}
		if req.fault {
			add(Injection, req.id, "", "")
			add(Impairment, req.id, "", "")
		}
		for _, check := range req.checks {
			if req.id == LostResponse && check == UpstreamAccepted {
				continue
			}
			if (req.id == RegistryFailure && check == TerminalReplay) || (req.id == LostResponse && check == ReplaySingleEffect) {
				add(Restoration, req.id, "", "")
			}
			add(Assertion, req.id, check, Pass)
		}
		if req.fault && req.id != RegistryFailure && req.id != LostResponse {
			add(Restoration, req.id, "", "")
		}
		add(ScenarioFinished, req.id, "", Pass)
	}
	add(Cleanup, "", "", Pass)
	add(RunFinished, "", "", "")
	events[len(events)-1].ElapsedNS = MinimumDurationNS
	return m, events
}

func encode(t *testing.T, m Manifest, events []Event) ([]byte, []byte) {
	t.Helper()
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var lines bytes.Buffer
	for i, event := range events {
		event.Sequence = uint64(i + 1)
		event.RunID = m.RunID
		event.Manifest = testDigest(string(manifest))
		if err := json.NewEncoder(&lines).Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	return manifest, lines.Bytes()
}

func check(t *testing.T, m Manifest, events []Event) Result {
	t.Helper()
	a, b := encode(t, m, events)
	return Verify(bytes.NewReader(a), bytes.NewReader(b))
}

func TestCoveredSyntheticContractNeverQualifies(t *testing.T) {
	m, events := fixture(t)
	r := check(t, m, events)
	if r.Source != m.Source || r.TargetPlatform != m.TargetPlatform || r.CandidateManifest != m.CandidateManifest || !digest.MatchString(r.Manifest) {
		t.Fatal("summary lost exact source/candidate/manifest binding")
	}
	if r.Outcome != NotQualified || !r.ContractValid || r.Reason != "subset_only" || r.RecordedFailure ||
		r.DurationNS != MinimumDurationNS || len(r.MissingGates) == 0 || r.Assertions != 25 {
		t.Fatalf("unexpected result: %+v", r)
	}
	// No network/clock/Docker operation or 24-hour wait took place. The fixture
	// contains declared timestamps only, which must never create a PASS signal.
	encoded, _ := json.Marshal(r)
	if bytes.Contains(encoded, []byte(`"outcome":"pass"`)) {
		t.Fatal("qualification pass leaked")
	}
	r.MissingGates[0] = "changed-by-caller"
	if check(t, m, events).MissingGates[0] == "changed-by-caller" {
		t.Fatal("shared result state")
	}
}

func TestFailureInvalidAndContradiction(t *testing.T) {
	for _, verdict := range []Verdict{Fail, Invalid} {
		t.Run(string(verdict), func(t *testing.T) {
			m, events := fixture(t)
			for i := range events {
				if events[i].Scenario == BaselineEarly && (events[i].Kind == Assertion || events[i].Kind == ScenarioFinished) {
					events[i].Verdict = verdict
				}
			}
			r := check(t, m, events)
			if verdict == Fail && (r.Outcome != Failed || !r.RecordedFailure || !r.ContractValid) {
				t.Fatalf("lost failure: %+v", r)
			}
			if verdict == Invalid && (r.Outcome != InvalidEvidence || r.ContractValid) {
				t.Fatal(r)
			}
			for i := range events {
				if events[i].Scenario == BaselineEarly && events[i].Kind == ScenarioFinished {
					events[i].Verdict = Pass
				}
			}
			if check(t, m, events).Outcome != InvalidEvidence {
				t.Fatal("contradictory summary accepted")
			}
		})
	}
	for _, verdict := range []Verdict{Fail, Invalid} {
		m, events := fixture(t)
		events[len(events)-2].Verdict = verdict
		r := check(t, m, events)
		if verdict == Fail && r.Outcome != Failed || verdict == Invalid && r.Outcome != InvalidEvidence {
			t.Fatal(r)
		}
	}
}

func TestEveryMandatoryCheckAndReceiptIsRequired(t *testing.T) {
	m, events := fixture(t)
	for i, event := range events {
		t.Run(fmt.Sprintf("drop-%d-%s-%s", i, event.Scenario, event.Check), func(t *testing.T) {
			copy := append([]Event(nil), events[:i]...)
			copy = append(copy, events[i+1:]...)
			if check(t, m, copy).Outcome != InvalidEvidence {
				t.Fatal("omitted event accepted")
			}
		})
		if event.Evidence != "" {
			copy := append([]Event(nil), events...)
			copy[i].Evidence = ""
			if check(t, m, copy).Outcome != InvalidEvidence {
				t.Fatal("missing receipt accepted")
			}
		}
	}
}

func TestMandatoryAdditionsHaveExplicitCausalChecks(t *testing.T) {
	m, events := fixture(t)
	for _, id := range []ScenarioID{LostResponse, RegistryFailure, BindData} {
		for _, kind := range []Kind{Assertion, Restoration} {
			copy := append([]Event(nil), events...)
			first, second := -1, -1
			for i, e := range copy {
				if e.Scenario == id && e.Kind == kind {
					if first < 0 {
						first = i
					} else {
						second = i
						break
					}
				}
			}
			if second >= 0 {
				copy[first].Check, copy[second].Check = copy[second].Check, copy[first].Check
				if check(t, m, copy).Outcome != InvalidEvidence {
					t.Fatal("reordered addition assertions accepted")
				}
			}
		}
	}
	// A registry restoration receipt cannot precede terminal failure;
	// replay of the lost response cannot precede downstream restoration.
	for _, id := range []ScenarioID{RegistryFailure, LostResponse} {
		copy := append([]Event(nil), events...)
		for i, e := range copy {
			if e.Scenario == id && e.Kind == Restoration {
				copy[i-1], copy[i] = copy[i], copy[i-1]
				break
			}
		}
		if check(t, m, copy).Outcome != InvalidEvidence {
			t.Fatal("premature restoration accepted")
		}
	}
	copy := append([]Event(nil), events...)
	for i, e := range copy {
		if e.Scenario == RegistryFailure && e.Kind == Restoration {
			copy[i], copy[i+1] = copy[i+1], copy[i]
			break
		}
	}
	if check(t, m, copy).Outcome != InvalidEvidence {
		t.Fatal("terminal replay before registry restoration accepted")
	}
}

func TestIdentityChronologyAndLifecycleRejects(t *testing.T) {
	mutations := map[string]func([]Event){
		"negative clock":       func(e []Event) { e[2].ElapsedNS = -1 },
		"clock reversal":       func(e []Event) { e[3].ElapsedNS = 0 },
		"short duration":       func(e []Event) { e[len(e)-1].ElapsedNS = MinimumDurationNS - 1 },
		"unknown scenario":     func(e []Event) { e[2].Scenario = "raw-private-path" },
		"unknown check":        func(e []Event) { e[2].Check = "unknown" },
		"unknown kind":         func(e []Event) { e[2].Kind = "qualified" },
		"unknown verdict":      func(e []Event) { e[2].Verdict = "success" },
		"duplicate start":      func(e []Event) { e[2] = e[1] },
		"bad receipt":          func(e []Event) { e[2].Evidence = "unknown" },
		"extra global receipt": func(e []Event) { e[0].Evidence = testDigest("unexpected") },
		"cleanup too early":    func(e []Event) { e[1] = e[len(e)-2] },
		"post finish":          func(e []Event) { e[2].Kind = RunFinished },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			m, events := fixture(t)
			mutate(events)
			if check(t, m, events).Outcome != InvalidEvidence {
				t.Fatal("invalid contract accepted")
			}
		})
	}
	m, events := fixture(t)
	a, b := encode(t, m, events)
	for _, bad := range [][]byte{
		bytes.Replace(b, []byte(`"sequence":2`), []byte(`"sequence":3`), 1),
		bytes.Replace(b, []byte(m.RunID), []byte("another-run"), 1),
		bytes.Replace(b, []byte(testDigest(string(a))), []byte(testDigest("different manifest")), 1),
		append(append([]byte(nil), b...), bytes.Split(b, []byte("\n"))[0]...),
	} {
		if Verify(bytes.NewReader(a), bytes.NewReader(bad)).Outcome != InvalidEvidence {
			t.Fatal("mixed/spliced evidence accepted")
		}
	}
}

func TestManifestAndExternalProofs(t *testing.T) {
	for name, mutate := range map[string]func(*Manifest){
		"legacy":             func(m *Manifest) { m.Version = "8C" },
		"partial revision":   func(m *Manifest) { m.Source = "1c989e2" },
		"unknown candidate":  func(m *Manifest) { m.CandidateManifest = "unknown" },
		"mutable candidate":  func(m *Manifest) { m.CandidateManifest = "image:latest" },
		"identical fixtures": func(m *Manifest) { m.FixtureB = m.FixtureA },
		"empty date":         func(m *Manifest) { m.StartedUTC = "" },
		"offset date":        func(m *Manifest) { m.StartedUTC = "2026-11-30T03:00:00+03:00" },
		"proof kind":         func(m *Manifest) { m.ExternalProofs = []ExternalProof{{Kind: "verified", Digest: testDigest("proof")}} },
		"proof digest":       func(m *Manifest) { m.ExternalProofs = []ExternalProof{{Kind: "signature", Digest: "unknown"}} },
	} {
		t.Run(name, func(t *testing.T) {
			m, e := fixture(t)
			mutate(&m)
			if check(t, m, e).Outcome != InvalidEvidence {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
	m, e := fixture(t)
	m.ExternalProofs = []ExternalProof{{Kind: "signature", Digest: testDigest("signature")}, {Kind: "checkpoint", Digest: testDigest("checkpoint")}}
	r := check(t, m, e)
	if r.Outcome != NotQualified || r.UnverifiedExternalProofs != 2 || len(r.MissingGates) == 0 {
		t.Fatal("unverified declarations became qualification", r)
	}
}

func TestTargetPlatformAndManifestAreExplicit(t *testing.T) {
	for _, platform := range []Platform{LinuxAMD64, LinuxARM64} {
		t.Run(string(platform), func(t *testing.T) {
			m, events := fixture(t)
			m.TargetPlatform = platform
			m.CandidateManifest = testDigest("candidate-" + string(platform))
			r := check(t, m, events)
			if r.Outcome != NotQualified || !r.ContractValid || r.TargetPlatform != platform || r.CandidateManifest != m.CandidateManifest || len(r.MissingGates) == 0 {
				t.Fatal("platform binding or qualification boundary lost", r)
			}
			output, err := json.Marshal(r)
			if err != nil || !bytes.Contains(output, []byte(`"target_platform":"`+string(platform)+`"`)) || bytes.Contains(output, []byte("candidate_amd64")) {
				t.Fatal("result omitted explicit platform or retained old subject")
			}
		})
	}
	for _, platform := range []Platform{"", "unknown", "amd64", "arm64", "darwin/arm64", "linux/AMD64", "linux/arm64/v8", "linux/arm64 ", "linux/386"} {
		m, events := fixture(t)
		m.TargetPlatform = platform
		if check(t, m, events).Outcome != InvalidEvidence {
			t.Fatal("unsupported platform accepted", platform)
		}
	}
	m, events := fixture(t)
	a, b := encode(t, m, events)
	for _, input := range []string{
		strings.Replace(string(a), `"target_platform":"linux/amd64",`, "", 1),
		strings.Replace(string(a), `"target_platform":"linux/amd64"`, `"target_platform":null`, 1),
		strings.Replace(string(a), `"target_platform":"linux/amd64"`, `"target_platform":"linux/amd64","target_platform":"linux/arm64"`, 1),
		strings.Replace(string(a), `"candidate_manifest":`, `"candidate_amd64":`, 1),
		strings.Replace(string(a), `"candidate_manifest":`, `"candidate_index":`, 1),
		strings.Replace(string(a), `"version":`, `"candidate_amd64":"`+m.CandidateManifest+`","version":`, 1),
		strings.Replace(strings.Replace(string(a), `"target_platform":"linux/amd64",`, "", 1), `"candidate_manifest":`, `"candidate_amd64":`, 1),
	} {
		r := Verify(strings.NewReader(input), bytes.NewReader(b))
		if r.Outcome != InvalidEvidence || r.Reason != "invalid_manifest" || r.TargetPlatform != "" {
			t.Fatal("missing/legacy architecture was inferred", r)
		}
	}
	// Reusing another platform's event stream cannot match the changed manifest.
	m.TargetPlatform = LinuxARM64
	armManifest, _ := encode(t, m, events)
	if Verify(bytes.NewReader(armManifest), bytes.NewReader(b)).Outcome != InvalidEvidence {
		t.Fatal("cross-platform manifest splice accepted")
	}
}

func TestContractInventoryCannotBeWeakened(t *testing.T) {
	first := RequiredChecks()
	if len(first) != 17 || len(first[LostResponse]) != 3 || len(first[RegistryFailure]) != 4 || len(first[BindData]) != 4 {
		t.Fatal("mandatory additions missing")
	}
	first[LostResponse][0] = "weakened"
	delete(first, RegistryFailure)
	second := RequiredChecks()
	if len(second) != 17 || second[LostResponse][0] != UpstreamAccepted {
		t.Fatal("shared inventory")
	}
	for _, id := range []ScenarioID{LostResponse, RegistryFailure, BindData} {
		m, events := fixture(t)
		var omitted []Event
		for _, event := range events {
			if event.Scenario != id {
				omitted = append(omitted, event)
			}
		}
		if check(t, m, omitted).Outcome != InvalidEvidence {
			t.Fatal("whole mandatory scenario omitted")
		}
	}
}

func TestFailureRemainsVisibleWhenLaterEvidenceInvalidatesRun(t *testing.T) {
	m, events := fixture(t)
	for i := range events {
		if events[i].Scenario == BaselineEarly && (events[i].Kind == Assertion || events[i].Kind == ScenarioFinished) {
			events[i].Verdict = Fail
		}
	}
	a, b := encode(t, m, events)
	b = append(b, []byte("not-json\n")...)
	r := Verify(bytes.NewReader(a), bytes.NewReader(b))
	if r.Outcome != InvalidEvidence || !r.RecordedFailure {
		t.Fatal("recorded failure hidden", r)
	}
}

func TestNestedProofJSONIsStrict(t *testing.T) {
	m, events := fixture(t)
	m.ExternalProofs = []ExternalProof{{Kind: "signature", Digest: testDigest("signature")}}
	a, b := encode(t, m, events)
	for _, bad := range []string{
		strings.Replace(string(a), `"kind":"signature"`, `"Kind":"signature"`, 1),
		strings.Replace(string(a), `"kind":"signature"`, `"kind":"signature","kind":"checkpoint"`, 1),
		strings.Replace(string(a), `"kind":"signature"`, `"kind":null`, 1),
		strings.Replace(string(a), `"kind":"signature"`, `"kind":"signature","verified":true`, 1),
	} {
		if Verify(strings.NewReader(bad), bytes.NewReader(b)).Outcome != InvalidEvidence {
			t.Fatal("unverified or malformed proof accepted")
		}
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) {
	return 0, errors.New("private-reader-error-do-not-echo")
}

func TestStrictBoundedReadersAndRedaction(t *testing.T) {
	m, events := fixture(t)
	a, b := encode(t, m, events)
	for _, input := range []string{
		"", "null", "[]", string(a) + " {}", `{"version":"genesis-evidence-v1","credential":"private"}`,
		strings.Replace(string(a), `"seed":0`, `"seed":0,"seed":1`, 1),
		strings.Replace(string(a), `"seed":0`, `"seed":null`, 1),
		strings.Replace(string(a), `"seed":0`, `"SEED":0`, 1),
		strings.Replace(string(a), `,"seed":0`, ``, 1),
		strings.Replace(string(a), `"seed":0`, `"seed":18446744073709551616`, 1),
		strings.Repeat(" ", maxManifest+1),
	} {
		if Verify(strings.NewReader(input), bytes.NewReader(b)).Outcome != InvalidEvidence {
			t.Fatal("malformed manifest accepted")
		}
	}
	for _, input := range []string{
		"", "\n", string(b) + "\n", string(b) + "not json", `{"stage":"final","status":"passed"}`,
		strings.Replace(string(b), `"elapsed_ns":0`, `"elapsed_ns":null`, 1),
		strings.Replace(string(b), `"elapsed_ns":0`, `"elapsed_ns":0,"elapsed_ns":1`, 1),
		strings.Replace(string(b), `"elapsed_ns":0`, `"Elapsed_NS":0`, 1),
		strings.Replace(string(b), `"elapsed_ns":0`, `"elapsed_ns":9223372036854775808`, 1),
		strings.Replace(string(b), `"kind":"run_started"`, `"kind":"run_started","credential":"private"`, 1),
		strings.Repeat(" ", maxLine+1), strings.Repeat("\n", maxEvents+1),
	} {
		if Verify(bytes.NewReader(a), strings.NewReader(input)).Outcome != InvalidEvidence {
			t.Fatal("malformed events accepted")
		}
	}
	for _, readers := range [][2]io.Reader{{nil, bytes.NewReader(b)}, {bytes.NewReader(a), nil}, {brokenReader{}, bytes.NewReader(b)}, {bytes.NewReader(a), brokenReader{}}} {
		r := Verify(readers[0], readers[1])
		output, _ := json.Marshal(r)
		if r.Outcome != InvalidEvidence || bytes.Contains(output, []byte("private")) {
			t.Fatal("reader error leaked or accepted")
		}
	}
}
