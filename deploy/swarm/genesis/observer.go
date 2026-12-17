package genesis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const ObserverVersion = "genesis-observer-rehearsal-v1"
const MaxObserverBody = 16 << 10

type ProbeID string
type ProbeStatus string
type ObserverEnd string

const (
	LiveProbe            ProbeID     = "live"
	ReadyProbe           ProbeID     = "ready"
	VersionProbe         ProbeID     = "version"
	Healthy              ProbeStatus = "healthy"
	NotReady             ProbeStatus = "not_ready"
	Unavailable          ProbeStatus = "unavailable"
	TimedOut             ProbeStatus = "timeout"
	InvalidResponse      ProbeStatus = "invalid_response"
	IdentityMismatch     ProbeStatus = "identity_mismatch"
	ProbeCancelled       ProbeStatus = "cancelled"
	ScheduleGap          ProbeStatus = "schedule_gap"
	ObserverCompleted    ObserverEnd = "completed"
	ObserverCancelled    ObserverEnd = "cancelled"
	ObservationFailures  ObserverEnd = "observations_failed"
	ObserverOutputFailed ObserverEnd = "output_failed"
)

var ErrObserverConfiguration = errors.New("observer_configuration_invalid")
var ErrObserverOutput = errors.New("observer_output_failed")
var buildVersion = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.+_-]{0,63}$`)

type ExpectedBuild struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
}

type ObserverOptions struct {
	BaseURL        string
	TargetPlatform Platform // declared target; not native-architecture proof
	Expected       ExpectedBuild
	Duration       time.Duration
	Interval       time.Duration
	RequestTimeout time.Duration
}

type ObserverSample struct {
	Schema        string      `json:"schema"`
	Type          string      `json:"type"`
	RunID         string      `json:"run_id"`
	Sequence      uint64      `json:"sequence"`
	Slot          uint64      `json:"slot"`
	Probe         ProbeID     `json:"probe"`
	ElapsedNS     int64       `json:"elapsed_ns"`
	ScheduledNS   int64       `json:"scheduled_ns"`
	LagNS         int64       `json:"lag_ns"`
	LatencyNS     int64       `json:"latency_ns"`
	HTTPStatus    int         `json:"http_status"`
	ResponseBytes int         `json:"response_bytes"`
	Status        ProbeStatus `json:"status"`
}

type ObserverSummary struct {
	Schema          string                 `json:"schema"`
	Type            string                 `json:"type"`
	RunID           string                 `json:"run_id"`
	Outcome         string                 `json:"outcome"`       // always rehearsal
	Qualification   Outcome                `json:"qualification"` // always not_qualified
	End             ObserverEnd            `json:"end"`
	TargetPlatform  Platform               `json:"target_platform"`
	Expected        ExpectedBuild          `json:"expected"`
	ElapsedNS       int64                  `json:"elapsed_ns"`
	PlannedSamples  uint64                 `json:"planned_samples"`
	RecordedSamples uint64                 `json:"recorded_samples"`
	Counts          map[ProbeStatus]uint64 `json:"counts"`
}

// ObserverBase accepts exactly a literal loopback HTTP origin with explicit
// port. No hostname/DNS, URL credentials, base path, query or fragment is allowed.
func ObserverBase(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.RawPath != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		return "", ErrObserverConfiguration
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != u.Port() {
		return "", ErrObserverConfiguration
	}
	base := "http://" + net.JoinHostPort(u.Hostname(), u.Port())
	if value != base && value != base+"/" {
		return "", ErrObserverConfiguration
	}
	return base, nil
}

func (o ObserverOptions) validate() (string, uint64, error) {
	base, err := ObserverBase(o.BaseURL)
	if err != nil || (o.TargetPlatform != LinuxAMD64 && o.TargetPlatform != LinuxARM64) || !revision.MatchString(o.Expected.Commit) || !buildVersion.MatchString(o.Expected.Version) ||
		o.Duration <= 0 || o.Duration > time.Hour || o.Interval <= 0 || o.RequestTimeout <= 0 || o.RequestTimeout > 10*time.Second {
		return "", 0, ErrObserverConfiguration
	}
	date, err := time.Parse(time.RFC3339Nano, o.Expected.BuildDate)
	if err != nil || date.IsZero() || !strings.HasSuffix(o.Expected.BuildDate, "Z") {
		return "", 0, ErrObserverConfiguration
	}
	slots := uint64((o.Duration-1)/o.Interval + 1)
	if slots > 3600 {
		return "", 0, ErrObserverConfiguration
	}
	return base, slots, nil
}

// Observe samples only public system endpoints. time.Time's local monotonic
// component drives scheduling and elapsed/latency fields; no input elapsed
// counter is trusted. Output is a separate rehearsal schema, never receipts for
// Verify. The caller must provide a bounded writer (an arbitrary blocked pipe
// cannot be given an I/O deadline through io.Writer).
func Observe(parent context.Context, o ObserverOptions, output io.Writer) (ObserverSummary, error) {
	base, slots, err := o.validate()
	if err != nil || parent == nil || output == nil {
		return ObserverSummary{}, ErrObserverConfiguration
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ObserverSummary{}, ErrObserverConfiguration
	}
	s := ObserverSummary{Schema: ObserverVersion, Type: "summary", RunID: hex.EncodeToString(random[:]), Outcome: "rehearsal", Qualification: NotQualified,
		TargetPlatform: o.TargetPlatform, Expected: o.Expected, PlannedSamples: slots * 3, Counts: make(map[ProbeStatus]uint64)}
	for _, status := range []ProbeStatus{Healthy, NotReady, Unavailable, TimedOut, InvalidResponse, IdentityMismatch, ProbeCancelled, ScheduleGap} {
		s.Counts[status] = 0
	}
	start := time.Now()
	ctx, cancel := context.WithDeadline(parent, start.Add(o.Duration))
	defer cancel()
	client, transport := loopbackClient(base, o.RequestTimeout)
	defer transport.CloseIdleConnections()
	encoder := json.NewEncoder(output)
	emit := func(sample ObserverSample) error {
		sample.Schema, sample.Type, sample.RunID = ObserverVersion, "sample", s.RunID
		sample.Sequence = s.RecordedSamples + 1
		if encoder.Encode(sample) != nil {
			return ErrObserverOutput
		}
		s.RecordedSamples++
		s.Counts[sample.Status]++
		return nil
	}
	var slot uint64
	for slot < slots && parent.Err() == nil {
		scheduled := time.Duration(slot) * o.Interval
		if delay := start.Add(scheduled).Sub(time.Now()); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		if parent.Err() != nil {
			break
		}
		late := time.Since(start) >= scheduled+o.Interval || ctx.Err() != nil
		for _, probe := range []ProbeID{LiveProbe, ReadyProbe, VersionProbe} {
			if parent.Err() != nil {
				break
			}
			sample := ObserverSample{Slot: slot, Probe: probe, ScheduledNS: int64(scheduled), ElapsedNS: int64(time.Since(start))}
			sample.LagNS = max(0, sample.ElapsedNS-sample.ScheduledNS)
			if late || ctx.Err() != nil {
				sample.Status = ScheduleGap
			} else {
				sample = observeRequest(ctx, client, base, o, sample)
			}
			if emit(sample) != nil {
				s.End = ObserverOutputFailed
				s.ElapsedNS = int64(time.Since(start))
				return s, ErrObserverOutput
			}
		}
		slot++
	}
	// Completing the last scheduled batch early does not shorten the window.
	if parent.Err() == nil && ctx.Err() == nil {
		<-ctx.Done()
	}
	s.ElapsedNS = int64(time.Since(start))
	s.End = ObserverCompleted
	if parent.Err() != nil {
		s.End = ObserverCancelled
	} else if s.Counts[Healthy] != s.PlannedSamples {
		s.End = ObservationFailures
	}
	if encoder.Encode(s) != nil {
		s.End = ObserverOutputFailed
		return s, ErrObserverOutput
	}
	return s, nil
}

func loopbackClient(base string, timeout time.Duration) (*http.Client, *http.Transport) {
	u, _ := url.Parse(base) // callers already enforce ObserverBase
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 8 << 10, ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != u.Host {
				return nil, ErrObserverConfiguration
			}
			return dialer.DialContext(ctx, "tcp", u.Host)
		}}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport
}

func observeRequest(parent context.Context, client *http.Client, base string, o ObserverOptions, sample ObserverSample) ObserverSample {
	ctx, cancel := context.WithTimeout(parent, o.RequestTimeout)
	defer cancel()
	start := time.Now()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/"+string(sample.Probe), nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		sample.Status = requestFailure(parent, err)
	} else {
		sample.HTTPStatus = response.StatusCode
		body, readErr := io.ReadAll(io.LimitReader(response.Body, MaxObserverBody+1))
		_ = response.Body.Close()
		sample.ResponseBytes = len(body)
		if readErr != nil {
			sample.Status = requestFailure(parent, readErr)
		} else if len(body) > MaxObserverBody {
			sample.Status = InvalidResponse
		} else {
			media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
			sample.Status = validateProbe(sample.Probe, response.StatusCode, media, response.Header.Get("Content-Encoding"), body, o.Expected)
		}
	}
	sample.LatencyNS = int64(time.Since(start))
	return sample
}

func requestFailure(parent context.Context, err error) ProbeStatus {
	if err != nil && (err.Error() == "api_protocol" || err.Error() == "api_body" || err.Error() == "api_request" || err.Error() == "request_budget" || err.Error() == "application_protocol" || err.Error() == "application_etag") {
		return InvalidResponse
	}
	if errors.Is(parent.Err(), context.Canceled) {
		return ProbeCancelled
	}
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) && networkError.Timeout() {
		return TimedOut
	}
	return Unavailable
}

type liveWire struct {
	Status string `json:"status"`
}
type readyWire struct {
	Status     string          `json:"status"`
	Code       string          `json:"code,omitempty"`
	Components json.RawMessage `json:"components"`
}
type componentsWire struct {
	Database string `json:"database"`
	Docker   string `json:"docker"`
	Swarm    string `json:"swarm"`
	Ingress  string `json:"ingress"`
}

func validateProbe(probe ProbeID, code int, media, encoding string, body []byte, expected ExpectedBuild) ProbeStatus {
	jsonBody := media == "application/json" && (encoding == "" || encoding == "identity")
	if probe == ReadyProbe && (code == 200 || code == 503) && jsonBody {
		var ready readyWire
		var components componentsWire
		if strict(body, &ready) == nil && strict(ready.Components, &components) == nil {
			validComponents := true
			for _, c := range []string{components.Database, components.Docker, components.Swarm, components.Ingress} {
				if c != "ready" && c != "not_checked" && c != "not_required" && c != "unavailable" {
					validComponents = false
				}
			}
			if validComponents && code == 200 && ready.Status == "ready" && ready.Code == "" && components.Database == "ready" && components.Docker == "ready" && components.Swarm == "ready" && (components.Ingress == "ready" || components.Ingress == "not_required") {
				return Healthy
			}
			if validComponents && code == 503 && ready.Status == "not_ready" {
				switch ready.Code {
				case "shutting_down", "database_unavailable", "docker_unavailable", "swarm_unavailable", "ingress_network_unavailable":
					return NotReady
				}
			}
		}
	}
	if code >= 500 {
		return Unavailable
	}
	if code != 200 || !jsonBody {
		return InvalidResponse
	}
	switch probe {
	case LiveProbe:
		var live liveWire
		if strict(body, &live) == nil && live.Status == "live" {
			return Healthy
		}
	case VersionProbe:
		var build ExpectedBuild
		if strict(body, &build) == nil {
			if build != expected {
				return IdentityMismatch
			}
			return Healthy
		}
	}
	return InvalidResponse
}
