package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
)

type syncedEvidence struct{ file *os.File }

func (w syncedEvidence) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if err == nil {
		err = w.file.Sync()
	}
	return n, err
}
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(status)
}
func run(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	fs := flag.NewFlagSet("genesis-scenarios", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o genesis.LiveCaseOptions
	var guard, apiKey, labKey, path, caseID string
	fs.BoolVar(&o.Disposable, "disposable-lab", false, "acknowledge the dedicated isolated lab")
	fs.BoolVar(&o.SingleController, "single-controller", false, "acknowledge no other controller/maintenance writer")
	fs.StringVar(&guard, "guard", "", "private pinned lab guard shared with the agent")
	fs.StringVar(&apiKey, "api-key-file", "", "private synthetic management API key")
	fs.StringVar(&labKey, "bridge-key-file", "", "separate private bridge key")
	fs.StringVar(&o.APIBase, "api-base", "", "literal management API loopback tunnel")
	fs.StringVar(&o.LabBase, "lab-base", "", "literal lab-agent loopback tunnel")
	fs.StringVar(&o.Expected.Version, "expected-version", "", "trusted expected build version")
	fs.StringVar(&o.Expected.BuildDate, "expected-build-date", "", "trusted expected UTC build date")
	fs.StringVar(&caseID, "case", "core", "runtime, h2, sse or core; not a full campaign")
	fs.StringVar(&path, "output", "", "new private evidence JSONL path")
	if fs.Parse(args) != nil || fs.NArg() != 0 || !o.Disposable || !o.SingleController || guard == "" || apiKey == "" || labKey == "" || path == "" {
		fmt.Fprintln(diagnostic, "live_cases_invocation_refused")
		return 2
	}
	var err error
	o.Guard, err = genesis.LoadLabGuard(guard)
	if err != nil {
		fmt.Fprintln(diagnostic, "live_cases_guard_refused")
		return 2
	}
	o.Expected.Commit = o.Guard.Source
	o.APIKey, err = genesis.CredentialFile(apiKey)
	if err != nil {
		fmt.Fprintln(diagnostic, "live_cases_api_key_refused")
		return 2
	}
	o.LabKey, err = genesis.CredentialFile(labKey)
	if err != nil {
		fmt.Fprintln(diagnostic, "live_cases_bridge_key_refused")
		return 2
	}
	o.Case = genesis.LiveCaseID(caseID)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		fmt.Fprintln(diagnostic, "live_cases_output_refused")
		return 2
	}
	if f.Chmod(0600) != nil {
		f.Close()
		fmt.Fprintln(diagnostic, "live_cases_output_failed")
		return 1
	}
	result := genesis.RunLiveCases(ctx, o, syncedEvidence{f})
	syncErr, closeErr := f.Sync(), f.Close()
	if syncErr != nil || closeErr != nil {
		result.End = "invalid"
	}
	if json.NewEncoder(out).Encode(result) != nil {
		return 1
	}
	if result.End == "configuration_invalid" {
		return 2
	}
	if result.End != "completed_subset" {
		return 1
	}
	return 0
}
