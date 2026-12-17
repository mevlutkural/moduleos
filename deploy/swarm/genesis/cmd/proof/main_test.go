package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeygenAndStageNeverExposePrivateInputOrOverwrite(t *testing.T) {
	dir, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	os.Chmod(dir, 0700)
	path := filepath.Join(dir, "signing.key")
	var out, diagnostic bytes.Buffer
	if run(context.Background(), []string{"--mode", "keygen", "--output", path}, &out, &diagnostic) != 0 {
		t.Fatal(diagnostic.String())
	}
	private, _ := os.ReadFile(path)
	if bytes.Contains(out.Bytes(), bytes.TrimSpace(private)) {
		t.Fatal("private signing key logged")
	}
	var public struct{ Schema, Public string }
	if json.Unmarshal(out.Bytes(), &public) != nil || public.Public == "" {
		t.Fatal("no public trust pin")
	}
	if run(context.Background(), []string{"--mode", "keygen", "--output", path}, &out, &diagnostic) != 2 {
		t.Fatal("key replaced")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(private, after) {
		t.Fatal("overwritten key")
	}
	source := filepath.Join(dir, "fixture-asset")
	os.WriteFile(source, []byte("synthetic public blob"), 0600)
	out.Reset()
	if run(context.Background(), []string{"--mode", "stage", "--source", source, "--directory", dir}, &out, &diagnostic) != 0 {
		t.Fatal(diagnostic.String())
	}
	if strings.Contains(out.String(), dir) || strings.Contains(out.String(), "synthetic public blob") {
		t.Fatal("path/raw data logged")
	}
}

func TestProofInvalidModesAndMissingNativeInputsRefuse(t *testing.T) {
	for _, args := range [][]string{nil, {"--mode", "native-pass"}, {"--mode", "verify"}, {"--mode", "capture-native", "--guard", "private-unknown-value"}, {"--mode", "sign-assurance"}, {"--mode", "assemble"}, {"--mode", "stage", "--source", "private-unknown-value"}, {"--mode", "keygen", "--output", ""}} {
		var out, err bytes.Buffer
		if run(context.Background(), args, &out, &err) != 2 || strings.Contains(out.String()+err.String(), "private-unknown-value") {
			t.Fatal("invalid invocation accepted/leaked")
		}
	}
}
