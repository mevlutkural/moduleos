package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestLabAgentCLIRefusesUnsafeInvocationWithoutHostAction(t *testing.T) {
	for _, args := range [][]string{nil, {"--unknown=private-value"}, {"--disposable-lab"}, {"--disposable-lab", "--guard", "private-path", "--key-file", "private-key", "--listen", "0.0.0.0:19091"}, {"--disposable-lab", "--guard", "private-path", "--key-file", "private-key", "--listen", "example.com:19091"}, {"--disposable-lab", "--guard", "private-path", "--key-file", "private-key"}} {
		var output bytes.Buffer
		if code := run(context.Background(), args, &output); code != 2 || strings.Contains(output.String(), "private-") {
			t.Fatal("unsafe invocation/echo", code)
		}
	}
}
