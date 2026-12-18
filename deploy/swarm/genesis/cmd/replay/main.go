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
	"time"

	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(status)
}

func run(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	fs := flag.NewFlagSet("genesis-replay", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o genesis.ReplayOptions
	var platform, keyFile string
	var keyFD int
	fs.BoolVar(&o.Disposable, "disposable-rehearsal", false, "explicit dedicated disposable lab acknowledgement")
	fs.StringVar(&o.BaseURL, "base-url", "", "literal loopback HTTP tunnel origin")
	fs.StringVar(&platform, "target-platform", "", "linux/amd64 or linux/arm64 declaration")
	fs.StringVar(&o.Expected.Commit, "expected-source", "", "full expected source SHA")
	fs.StringVar(&o.Expected.Version, "expected-version", "", "expected build version")
	fs.StringVar(&o.Expected.BuildDate, "expected-build-date", "", "expected UTC build date")
	fs.StringVar(&o.Image, "fixture-image", "", "prepared digest-pinned fixture image")
	fs.StringVar(&keyFile, "key-file", "", "private regular credential file")
	fs.IntVar(&keyFD, "key-fd", -1, "read-only inherited regular descriptor at offset zero")
	fs.DurationVar(&o.Timeout, "timeout", 5*time.Minute, "overall scenario deadline, maximum 10m")
	fs.DurationVar(&o.RequestTimeout, "request-timeout", 3*time.Second, "per-request deadline, maximum 10s")
	fs.DurationVar(&o.PollInterval, "poll-interval", time.Second, "bounded convergence polling")
	if fs.Parse(args) != nil || fs.NArg() != 0 || !o.Disposable || (keyFile == "") == (keyFD < 0) {
		fmt.Fprintln(diagnostic, "replay_configuration_invalid")
		return 2
	}
	var err error
	if keyFile != "" {
		o.Credential, err = genesis.CredentialFile(keyFile)
	} else {
		o.Credential, err = genesis.CredentialFD(keyFD)
	}
	if err != nil {
		fmt.Fprintln(diagnostic, "replay_credential_invalid")
		return 2
	}
	o.TargetPlatform = genesis.Platform(platform)
	result := genesis.ReplayLostResponse(ctx, o)
	if json.NewEncoder(out).Encode(result) != nil {
		fmt.Fprintln(diagnostic, "replay_output_failed")
		return 1
	}
	if result.Reason == "configuration" {
		return 2
	}
	if result.End != "completed" {
		return 1
	}
	return 0 // one rehearsal case only, never release PASS
}
