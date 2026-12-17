package main

import (
	"bytes"
	"context"
	"testing"
)

func TestCLIRefusesUnguardedOrAmbiguousCredentialsWithoutEcho(t *testing.T) {
	for _, args := range [][]string{
		{"--key-file", "private-key-path"},
		{"--disposable-rehearsal"},
		{"--disposable-rehearsal", "--key-file", "private-key-path", "--key-fd", "3"},
		{"--disposable-rehearsal", "--key-file", "private-missing-key-path"},
		{"--disposable-rehearsal", "--key-fd", "0"},
		{"--unknown=private-key"},
	} {
		var output, diagnostic bytes.Buffer
		if code := run(context.Background(), args, &output, &diagnostic); code != 2 || output.Len() != 0 || bytes.Contains(diagnostic.Bytes(), []byte("private")) {
			t.Fatal("unsafe CLI or leaked argument", code, diagnostic.String())
		}
	}
}
