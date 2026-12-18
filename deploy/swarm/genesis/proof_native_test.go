package genesis

import (
	"encoding/json"
	"testing"
)

func TestNativeProbeContentType(t *testing.T) {
	build := observerOptions("").Expected
	version, err := json.Marshal(build)
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []struct {
		id   ProbeID
		body []byte
	}{
		{LiveProbe, []byte(`{"status":"live"}`)},
		{ReadyProbe, []byte(`{"status":"ready","components":{"database":"ready","docker":"ready","swarm":"ready","ingress":"not_required"}}`)},
		{VersionProbe, version},
	} {
		t.Run(string(probe.id), func(t *testing.T) {
			for _, media := range []string{"application/json", "application/json; charset=utf-8", `application/json; charset="utf-8"`} {
				if got := nativeProbeStatus(probe.id, 200, media, "", probe.body, build); got != Healthy {
					t.Fatalf("valid JSON media type %q: got %v", media, got)
				}
			}
			for _, media := range []string{"", "text/plain; charset=utf-8", "application/json; charset", `application/json; charset="utf-8`, "application/json; charset=utf-8; charset=ascii", "application/json, text/plain"} {
				if got := nativeProbeStatus(probe.id, 200, media, "", probe.body, build); got != InvalidResponse {
					t.Fatalf("invalid JSON media type %q: got %v", media, got)
				}
			}
			if got := nativeProbeStatus(probe.id, 200, "application/json; charset=utf-8", "gzip", probe.body, build); got != InvalidResponse {
				t.Fatalf("encoded body accepted: %v", got)
			}
			if got := nativeProbeStatus(probe.id, 200, "application/json; charset=utf-8", "", []byte(`{`), build); got != InvalidResponse {
				t.Fatalf("malformed JSON accepted: %v", got)
			}
		})
	}
}
