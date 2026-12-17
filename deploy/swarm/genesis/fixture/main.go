// Deterministic test-only workload; never a ModuleOS production component.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"
)

var variant = "a"
var fixtureRun = regexp.MustCompile(`^genesis-[a-f0-9]{16}$`)

func validVariant(v string) bool { return v == "a" || v == "b" || v == "c" }

type fixture struct {
	root string
	run  string
}

func (f fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery != "" {
		w.WriteHeader(400)
		return
	}
	if r.URL.Path == "/" && r.Method == "GET" {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "ops-%s-%s\n", f.run, variant)
		return
	}
	seed := r.URL.Path == "/marker/seed" && r.Method == "POST"
	if !seed && (r.URL.Path != "/marker" || r.Method != "GET") {
		w.WriteHeader(404)
		return
	}
	root, err := os.OpenRoot(f.root)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	defer root.Close()
	content := []byte("moduleos-genesis-bind-v1\n" + f.run + "\n")
	if seed {
		data, err := io.ReadAll(io.LimitReader(r.Body, 257))
		if err != nil || len(data) != 0 {
			w.WriteHeader(400)
			return
		}
		file, err := root.OpenFile("marker", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) {
			w.WriteHeader(409)
			return
		}
		if err != nil {
			w.WriteHeader(500)
			return
		}
		n, err := file.Write(content)
		if err == nil && n == len(content) {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err != nil || closeErr != nil || n != len(content) {
			w.WriteHeader(500)
			return
		}
		dir, err := root.Open(".")
		if err != nil {
			w.WriteHeader(500)
			return
		}
		err = dir.Sync()
		_ = dir.Close()
		if err != nil {
			w.WriteHeader(500)
			return
		}
	}
	before, err := root.Lstat("marker")
	if os.IsNotExist(err) {
		w.WriteHeader(404)
		return
	}
	if err != nil || !before.Mode().IsRegular() {
		w.WriteHeader(422)
		return
	}
	file, err := root.Open("marker")
	if err != nil {
		w.WriteHeader(500)
		return
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) {
		w.WriteHeader(422)
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, 257))
	if err != nil || len(data) > 256 || string(data) != string(content) {
		w.WriteHeader(422)
		return
	}
	hash := sha256.Sum256(data)
	_ = json.NewEncoder(w).Encode(struct {
		RunID string `json:"run_id"`
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
	}{f.run, "sha256:" + hex.EncodeToString(hash[:]), len(data)})
}

func main() {
	run := os.Getenv("GENESIS_RUN_ID")
	if run == "" {
		run = os.Getenv("OPS_MARKER")
	}
	if !fixtureRun.MatchString(run) || os.Getenv("OPS_MARKER") != run || !validVariant(variant) {
		os.Exit(2)
	}
	if len(os.Args) == 2 && (os.Args[1] == "marker-read" || os.Args[1] == "marker-seed") {
		if !requestMarker(os.Args[1]) {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		os.Exit(2)
	}
	if os.Getenv("OPS_CRASH") == "1" {
		time.Sleep(100 * time.Millisecond)
		os.Exit(23)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				log.Printf("ops-%s-%s", run, variant)
			}
		}
	}()
	server := &http.Server{Addr: ":8080", Handler: fixture{"/data", run}, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: time.Second, MaxHeaderBytes: 8192}
	go func() {
		<-ctx.Done()
		deadline, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = server.Shutdown(deadline)
	}()
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}

func requestMarker(action string) bool {
	method, path := "GET", "/marker"
	if action == "marker-seed" {
		method, path = "POST", "/marker/seed"
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 4096}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	r, _ := http.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
	response, err := client.Do(r)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	result := struct {
		Code  int    `json:"code"`
		RunID string `json:"run_id"`
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
	}{Code: response.StatusCode}
	if response.StatusCode == 200 {
		data, err := io.ReadAll(io.LimitReader(response.Body, 1025))
		var body struct {
			RunID string `json:"run_id"`
			Hash  string `json:"hash"`
			Bytes int    `json:"bytes"`
		}
		if err != nil || len(data) > 1024 || json.Unmarshal(data, &body) != nil {
			return false
		}
		result.RunID, result.Hash, result.Bytes = body.RunID, body.Hash, body.Bytes
	}
	return json.NewEncoder(os.Stdout).Encode(result) == nil
}
