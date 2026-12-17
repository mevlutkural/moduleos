package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestUncachedRegistryVariantIsARealDistinctRunnableFixture(t *testing.T) {
	previous := variant
	defer func() { variant = previous }()
	for _, v := range []string{"a", "b", "c"} {
		if !validVariant(v) {
			t.Fatalf("required variant %s refused", v)
		}
		variant = v
		w := httptest.NewRecorder()
		fixture{t.TempDir(), "genesis-aaaaaaaaaaaaaaaa"}.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != 200 || w.Body.String() != "ops-genesis-aaaaaaaaaaaaaaaa-"+v+"\n" {
			t.Fatal("wrong fixture variant")
		}
	}
	for _, v := range []string{"", "unknown", "../../host", "a\n"} {
		if validVariant(v) {
			t.Fatal("unsupported variant accepted")
		}
	}
}

func TestMarkerSeedFlushReadNoReseedAcrossVariants(t *testing.T) {
	dir := t.TempDir()
	run := "genesis-aaaaaaaaaaaaaaaa"
	handler := fixture{dir, run}
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	if call("GET", "/marker").Code != 404 {
		t.Fatal("missing marker hidden")
	}
	w := call("POST", "/marker/seed")
	if w.Code != 200 {
		t.Fatal("seed failed", w.Code)
	}
	expected := []byte("moduleos-genesis-bind-v1\n" + run + "\n")
	data, _ := os.ReadFile(filepath.Join(dir, "marker"))
	if string(data) != string(expected) {
		t.Fatal("wrong durable bytes")
	}
	var proof struct {
		RunID string `json:"run_id"`
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
	}
	if json.Unmarshal(w.Body.Bytes(), &proof) != nil {
		t.Fatal("proof JSON")
	}
	sum := sha256.Sum256(expected)
	if proof.RunID != run || proof.Hash != "sha256:"+hex.EncodeToString(sum[:]) || proof.Bytes != len(expected) {
		t.Fatal("wrong marker proof")
	}
	if call("POST", "/marker/seed").Code != 409 {
		t.Fatal("marker recreated")
	}
	old := variant
	variant = "b"
	defer func() { variant = old }()
	if call("GET", "/marker").Body.String() != w.Body.String() {
		t.Fatal("variant changed stored data")
	}
	if os.WriteFile(filepath.Join(dir, "marker"), []byte("changed"), 0600) != nil {
		t.Fatal("fixture")
	}
	if call("GET", "/marker").Code != 422 {
		t.Fatal("corrupted marker accepted")
	}
	if call("POST", "/marker/seed").Code != 409 {
		t.Fatal("corrupt marker reseeded")
	}
}

func TestMarkerSymlinkAndUnsupportedRequestsRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside")
	if os.WriteFile(target, []byte("private"), 0600) != nil || os.Symlink(target, filepath.Join(dir, "marker")) != nil {
		t.Fatal("fixture")
	}
	h := fixture{dir, "genesis-aaaaaaaaaaaaaaaa"}
	for _, test := range []struct {
		method, path string
		status       int
	}{{"GET", "/marker", 422}, {"POST", "/marker/seed", 409}, {"DELETE", "/marker", 404}, {"GET", "/marker?path=private", 400}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(test.method, test.path, nil))
		if w.Code != test.status {
			t.Fatal("unsafe marker request accepted", w.Code)
		}
	}
}
