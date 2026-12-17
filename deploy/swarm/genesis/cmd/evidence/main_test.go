package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestEvidenceCLIRefusesUnpinnedInputs(t *testing.T) {
	for _, args := range [][]string{nil, {"--mode", "campaign", "--guard", "private-guard", "--evidence", "private-evidence"}, {"--unknown=private-value"}} {
		var out, diagnostic bytes.Buffer
		if run(context.Background(), args, &out, &diagnostic) != 2 || out.Len() != 0 || strings.Contains(diagnostic.String(), "private") {
			t.Fatal("unsafe evidence invocation")
		}
	}
}
