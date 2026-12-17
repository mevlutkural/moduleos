package genesis

import (
	"encoding/json"
	"mime"
	"strings"
	"time"
)

type ProbeProof struct {
	Schema    string         `json:"schema"`
	Origin    string         `json:"origin"`
	Probe     ProbeID        `json:"probe"`
	HTTP      int            `json:"http"`
	Status    ProbeStatus    `json:"status"`
	Reason    string         `json:"reason"`
	LatencyNS int64          `json:"latency_ns"`
	Build     *ExpectedBuild `json:"build,omitempty"`
}

func validProbeProof(p ProbeProof) bool {
	if p.Schema != semanticVersion || p.HTTP < 0 || p.HTTP > 599 || p.LatencyNS < 0 {
		return false
	}
	if p.Origin != "observed" && p.Origin != "direct" && p.Origin != "canary" && p.Origin != "ingress" {
		return false
	}
	switch p.Probe {
	case LiveProbe, ReadyProbe, VersionProbe, directCanary, ingressCanary:
	default:
		return false
	}
	switch p.Status {
	case Healthy, NotReady, Unavailable, TimedOut, InvalidResponse, IdentityMismatch, ProbeCancelled:
	default:
		return false
	}
	switch p.Reason {
	case "", "docker_unavailable", "shutting_down", "database_unavailable", "swarm_unavailable", "ingress_network_unavailable":
	default:
		return false
	}
	if p.Build != nil && p.Probe != VersionProbe {
		return false
	}
	if p.Status == Healthy && (p.HTTP != 200 || p.Reason != "" || p.Probe == VersionProbe && p.Build == nil) {
		return false
	}
	if p.Status == NotReady && (p.Probe != ReadyProbe || p.HTTP != 503 || p.Reason == "") {
		return false
	}
	if (p.Status == TimedOut || p.Status == ProbeCancelled) && p.HTTP != 0 {
		return false
	}
	if p.Build != nil && p.Status != Healthy {
		return false
	}
	if p.Build != nil {
		if !revision.MatchString(p.Build.Commit) || !buildVersion.MatchString(p.Build.Version) {
			return false
		}
		if _, e := time.Parse(time.RFC3339Nano, p.Build.BuildDate); e != nil {
			return false
		}
	}
	return true
}
func observePublicProbe(origin, path string, r apiResponse, expected ExpectedBuild) *ProbeProof {
	if !strings.HasPrefix(path, "/api/v1/") {
		return nil
	}
	p := ProbeID(strings.TrimPrefix(path, "/api/v1/"))
	if p != LiveProbe && p != ReadyProbe && p != VersionProbe {
		return nil
	}
	result := &ProbeProof{Schema: semanticVersion, Origin: origin, Probe: p, HTTP: r.code, LatencyNS: r.latency, Status: Unavailable}
	if r.code == 0 {
		return result
	}
	media, _, _ := mime.ParseMediaType(r.header.Get("Content-Type"))
	result.Status = validateProbe(p, r.code, media, r.header.Get("Content-Encoding"), r.body, expected)
	if p == VersionProbe && result.Status == Healthy {
		result.Build = &expected
	}
	if p == ReadyProbe && result.Status == NotReady {
		var b readyWire
		if strict(r.body, &b) == nil {
			result.Reason = b.Code
		}
	}
	return result
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
