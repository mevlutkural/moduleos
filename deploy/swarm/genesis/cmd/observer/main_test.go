package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCLIConfigurationDoesNotEchoArguments(t *testing.T) {
	for _, args := range [][]string{{"--base-url", "http://user:private-key@127.0.0.1:1"}, {"--unknown=private-key"}, {"--duration=private-key"}, {"private-key"}} {
		var output, diagnostic bytes.Buffer
		if run(context.Background(), args, &output, &diagnostic) != 2 || output.Len() != 0 || diagnostic.String() != "observer_configuration_invalid\n" {
			t.Fatal("untrusted argument leaked", diagnostic.String())
		}
	}
}

func TestCLIRunsOnlyARehearsal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/live":
			fmt.Fprint(w, `{"status":"live"}`)
		case "/api/v1/ready":
			fmt.Fprint(w, `{"status":"ready","components":{"database":"ready","docker":"ready","swarm":"ready","ingress":"not_required"}}`)
		case "/api/v1/version":
			fmt.Fprintf(w, `{"version":"dev","commit":"%s","build_date":"2026-11-30T00:00:00Z"}`, strings.Repeat("a", 40))
		default:
			t.Error("arbitrary endpoint")
		}
	}))
	defer server.Close()
	args := []string{"--base-url", server.URL, "--target-platform", "linux/arm64", "--expected-source", strings.Repeat("a", 40), "--expected-version", "dev", "--expected-build-date", "2026-11-30T00:00:00Z", "--duration", "150ms", "--interval", "1s"}
	var output, diagnostic bytes.Buffer
	if code := run(context.Background(), args, &output, &diagnostic); code != 0 || diagnostic.Len() != 0 || !strings.Contains(output.String(), `"qualification":"not_qualified"`) || !strings.Contains(output.String(), `"outcome":"rehearsal"`) {
		t.Fatal("CLI did not mark rehearsal", code)
	}
	args[7] = "wrong-version"
	output.Reset()
	diagnostic.Reset()
	if code := run(context.Background(), args, &output, &diagnostic); code != 1 || !strings.Contains(output.String(), "identity_mismatch") {
		t.Fatal("CLI accepted mismatch", code)
	}
}
