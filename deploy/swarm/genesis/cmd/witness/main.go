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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}
func run(ctx context.Context, args []string, out io.Writer) int {
	f := flag.NewFlagSet("genesis-witness", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var config, address string
	f.StringVar(&config, "config", "", "private frozen witness configuration")
	f.StringVar(&address, "listen", "127.0.0.1:19092", "literal loopback listener")
	if f.Parse(args) != nil || f.NArg() != 0 || config == "" {
		fmt.Fprintln(out, "witness_configuration_invalid")
		return 2
	}
	if _, e := genesis.ObserverBase("http://" + address); e != nil {
		fmt.Fprintln(out, "witness_listener_refused")
		return 2
	}
	w, e := genesis.NewWitness(config)
	if e != nil {
		fmt.Fprintln(out, "witness_preparation_refused")
		return 2
	}
	defer w.Close()
	bounded, stop := context.WithTimeout(ctx, 27*time.Hour)
	defer stop()
	if genesis.ServeWitness(bounded, address, w) != nil {
		fmt.Fprintln(out, "witness_server_failed")
		return 1
	}
	return 0
}
