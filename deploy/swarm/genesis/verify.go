package genesis

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"time"
)

const maxManifest = 64 << 10
const maxEvents = 4 << 20
const maxLine = 16 << 10

var revision = regexp.MustCompile(`^[a-f0-9]{40}$`)
var digest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var runID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Verify accepts only the versioned manifest and scenario-level JSONL, not raw
// probes or filesystem paths. Limits bound offline parsing work. It verifies
// declarations/coverage, never the truth or external provenance of receipts.
func Verify(manifest, events io.Reader) Result {
	r := Result{Outcome: InvalidEvidence, Reason: "invalid_manifest", MissingGates: unresolved()}
	if manifest == nil || events == nil {
		return r
	}
	data, err := io.ReadAll(io.LimitReader(manifest, maxManifest+1))
	var m Manifest
	if err != nil || len(data) > maxManifest || strict(data, &m) != nil || !validManifest(m) {
		return r
	}
	hash := sha256.Sum256(data)
	manifestDigest := "sha256:" + hex.EncodeToString(hash[:])
	r.Source, r.TargetPlatform, r.CandidateManifest, r.Manifest = m.Source, m.TargetPlatform, m.CandidateManifest, manifestDigest
	r.UnverifiedExternalProofs = len(m.ExternalProofs)
	r.Reason = "invalid_events"
	limited := &io.LimitedReader{R: events, N: maxEvents + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 1024), maxLine)
	states := make(map[ScenarioID]*scenarioState)
	for _, req := range requirements {
		states[req.id] = &scenarioState{req: req}
	}
	var sequence uint64
	var last int64
	started, finished, cleanup, invalid := false, false, false, false
	for scanner.Scan() {
		var e Event
		if strict(scanner.Bytes(), &e) != nil || finished || e.Sequence != sequence+1 ||
			e.ElapsedNS < last || e.ElapsedNS < 0 || e.RunID != m.RunID || e.Manifest != manifestDigest {
			return r
		}
		sequence, last = e.Sequence, e.ElapsedNS
		r.DurationNS = last
		if e.Kind != Assertion && e.Check != "" {
			return r
		}
		if e.Kind != Assertion && e.Kind != ScenarioFinished && e.Kind != Cleanup && e.Verdict != "" {
			return r
		}
		switch e.Kind {
		case RunStarted:
			if started || sequence != 1 || last != 0 || e.Scenario != "" || e.Evidence != "" {
				return r
			}
			started = true
		case RunFinished:
			if !started || !cleanup || e.Scenario != "" || e.Evidence != "" {
				return r
			}
			finished = true
		case Cleanup:
			if !started || cleanup || e.Scenario != "" || !digest.MatchString(e.Evidence) || !verdict(e.Verdict) {
				return r
			}
			for _, state := range states {
				if !state.finished {
					return r
				}
			}
			cleanup = true
			r.RecordedFailure = r.RecordedFailure || e.Verdict == Fail
			invalid = invalid || e.Verdict == Invalid
		default:
			state := states[e.Scenario]
			if !started || cleanup || state == nil || !state.accept(e) {
				return r
			}
			if e.Kind == Assertion {
				r.Assertions++
				r.RecordedFailure = r.RecordedFailure || e.Verdict == Fail
				invalid = invalid || e.Verdict == Invalid
			}
		}
	}
	if scanner.Err() != nil || limited.N == 0 || !finished || last < MinimumDurationNS {
		return r
	}
	if invalid {
		r.Reason = "recorded_invalid"
		return r
	}
	r.ContractValid = true
	if r.RecordedFailure {
		r.Outcome, r.Reason = Failed, "recorded_failure"
	} else {
		r.Outcome, r.Reason = NotQualified, "subset_only"
	}
	return r
}

func validManifest(m Manifest) bool {
	if m.Version != Version || !runID.MatchString(m.RunID) || !revision.MatchString(m.Source) {
		return false
	}
	if m.TargetPlatform != LinuxAMD64 && m.TargetPlatform != LinuxARM64 {
		return false
	}
	for _, value := range []string{m.CandidateManifest, m.FixtureA, m.FixtureB, m.Harness, m.Rubric, m.Environment, m.Workload} {
		if !digest.MatchString(value) {
			return false
		}
	}
	if m.FixtureA == m.FixtureB {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, m.StartedUTC)
	if err != nil || t.IsZero() || m.StartedUTC[len(m.StartedUTC)-1:] != "Z" {
		return false
	}
	for _, proof := range m.ExternalProofs {
		if (proof.Kind != "signature" && proof.Kind != "checkpoint") || !digest.MatchString(proof.Digest) {
			return false
		}
	}
	return true
}

func verdict(v Verdict) bool { return v == Pass || v == Fail || v == Invalid }

type scenarioState struct {
	req               requirement
	started, finished bool
	faultStage        int
	checks            int
	failed, invalid   bool
}

func (s *scenarioState) accept(e Event) bool {
	if s.finished {
		return false
	}
	switch e.Kind {
	case ScenarioStarted:
		if s.started || e.Evidence != "" {
			return false
		}
		s.started = true
	case Injection, Impairment, Restoration:
		if !s.started || !s.req.fault || !digest.MatchString(e.Evidence) {
			return false
		}
		want := map[Kind]int{Injection: 0, Impairment: 1, Restoration: 2}[e.Kind]
		if s.faultStage != want {
			return false
		}
		if s.req.id == LostResponse && ((e.Kind == Injection && s.checks != 1) || (e.Kind == Restoration && s.checks != 2)) {
			return false
		}
		if s.req.id == RegistryFailure && e.Kind == Restoration && s.checks != 2 {
			return false
		}
		s.faultStage++
	case Assertion:
		if !s.started || s.checks >= len(s.req.checks) || e.Check != s.req.checks[s.checks] ||
			!verdict(e.Verdict) || !digest.MatchString(e.Evidence) {
			return false
		}
		if s.req.id == RegistryFailure && (((e.Check == UncachedUnavailable || e.Check == TerminalFailure) && s.faultStage != 2) || ((e.Check == TerminalReplay || e.Check == FreshRecovery) && s.faultStage != 3)) {
			return false
		}
		if s.req.id == LostResponse {
			stage := map[CheckID]int{UpstreamAccepted: 0, ClientLostResponse: 2, ReplaySingleEffect: 3}[e.Check]
			if s.faultStage != stage {
				return false
			}
		} else if s.req.fault && s.req.id != RegistryFailure && s.faultStage < 2 {
			return false
		}
		s.checks++
		s.failed = s.failed || e.Verdict == Fail
		s.invalid = s.invalid || e.Verdict == Invalid
	case ScenarioFinished:
		if !s.started || e.Evidence != "" || s.checks != len(s.req.checks) || (s.req.fault && s.faultStage != 3) {
			return false
		}
		want := Pass
		if s.failed {
			want = Fail
		}
		if s.invalid {
			want = Invalid
		}
		if e.Verdict != want {
			return false
		}
		s.finished = true
	default:
		return false
	}
	return true
}

// strict rejects duplicate/unknown keys, trailing values, excessive nesting and
// type/range errors. JSONL blanks and legacy 8C events are deliberately invalid.
func strict(data []byte, target any) error {
	if err := exactFields(data, reflect.TypeOf(target).Elem()); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := uniqueValue(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("invalid_json")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

// encoding/json accepts case aliases and null scalar values by default. The
// wire contract does not: required means present and non-null, with exact keys.
func exactFields(data []byte, typ reflect.Type) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return fmt.Errorf("invalid_json")
	}
	allowed := make(map[string]bool)
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag, optional, _ := strings.Cut(field.Tag.Get("json"), ",")
		allowed[tag] = true
		value, exists := object[tag]
		if !exists && optional == "omitempty" {
			continue
		}
		if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("invalid_json")
		}
		if field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Struct {
			var entries []json.RawMessage
			if json.Unmarshal(value, &entries) != nil {
				return fmt.Errorf("invalid_json")
			}
			for _, entry := range entries {
				if err := exactFields(entry, field.Type.Elem()); err != nil {
					return err
				}
			}
		}
	}
	for key := range object {
		if !allowed[key] {
			return fmt.Errorf("invalid_json")
		}
	}
	return nil
}

func uniqueValue(d *json.Decoder, depth int) error {
	if depth > 16 {
		return fmt.Errorf("invalid_json")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return fmt.Errorf("invalid_json")
			}
			seen[name] = true
			if err := uniqueValue(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueValue(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("invalid_json")
	}
	_, err = d.Token()
	return err
}
