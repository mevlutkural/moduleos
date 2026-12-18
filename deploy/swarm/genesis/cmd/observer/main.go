package main

import (
	"context"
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

func run(ctx context.Context, args []string, output, diagnostic io.Writer) int {
	fs := flag.NewFlagSet("genesis-observer", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // flag errors can contain untrusted credential/URL text
	var o genesis.ObserverOptions
	var platform string
	fs.StringVar(&o.BaseURL, "base-url", "", "explicit loopback HTTP origin")
	fs.StringVar(&platform, "target-platform", "", "linux/amd64 or linux/arm64 (declaration only)")
	fs.StringVar(&o.Expected.Commit, "expected-source", "", "full expected source revision")
	fs.StringVar(&o.Expected.Version, "expected-version", "", "expected version")
	fs.StringVar(&o.Expected.BuildDate, "expected-build-date", "", "expected UTC build timestamp")
	fs.DurationVar(&o.Duration, "duration", 30*time.Second, "short rehearsal duration (at most 1h)")
	fs.DurationVar(&o.Interval, "interval", 5*time.Second, "sampling batch interval")
	fs.DurationVar(&o.RequestTimeout, "request-timeout", 2*time.Second, "per-request deadline (at most 10s)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(diagnostic, "observer_configuration_invalid")
		return 2
	}
	o.TargetPlatform = genesis.Platform(platform)
	summary, err := genesis.Observe(ctx, o, output)
	if err != nil {
		if err == genesis.ErrObserverConfiguration {
			fmt.Fprintln(diagnostic, "observer_configuration_invalid")
			return 2
		}
		fmt.Fprintln(diagnostic, "observer_output_failed")
		return 1
	}
	if summary.End != genesis.ObserverCompleted {
		return 1
	}
	return 0 // rehearsal completed only; JSON qualification remains not_qualified
}
