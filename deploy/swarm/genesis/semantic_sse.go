package genesis

import "time"

type SSEProof struct {
	Schema string `json:"schema"`
	Stage  string `json:"stage"`
	Stream string `json:"stream"`
	App    string `json:"app"`
	HTTP   int    `json:"http"`
	Reason string `json:"reason"`
	UTC    string `json:"utc,omitempty"`
}

func validSSEProof(p SSEProof) bool {
	if p.Stage == "end" {
		if _, e := time.Parse(time.RFC3339Nano, p.UTC); e != nil {
			return false
		}
	} else if p.UTC != "" {
		return false
	}
	if p.Schema != semanticVersion || !labSession.MatchString(p.Stream) || !uuidText.MatchString(p.App) {
		return false
	}
	switch p.Stage {
	case "admitted":
		return p.HTTP == 200 && (p.Reason == "frame" || p.Reason == "slow")
	case "rejected":
		return p.HTTP == 429 && p.Reason == "limit"
	case "closed":
		return p.HTTP == 0 && p.Reason == "cancelled"
	case "end":
		return p.HTTP == 0 && (p.Reason == "eof" || p.Reason == "remote_truncated" || p.Reason == "cancelled" || p.Reason == "malformed" || p.Reason == "read_error")
	}
	return false
}
