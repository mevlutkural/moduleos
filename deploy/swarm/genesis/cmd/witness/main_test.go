package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestWitnessCLIRefusesRemoteAndUnknownInputWithoutEcho(t *testing.T) {
	for _, args := range [][]string{nil, {"--config", "private-key", "--listen", "0.0.0.0:19092"}, {"--unknown=private-value"}} {
		var out bytes.Buffer
		if code := run(context.Background(), args, &out); code != 2 || strings.Contains(out.String(), "private") {
			t.Fatal("unsafe witness invocation")
		}
	}
}
