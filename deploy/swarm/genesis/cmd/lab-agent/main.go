package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := run(ctx, os.Args[1:], os.Stderr)
	cancel()
	os.Exit(status)
}
func run(ctx context.Context, args []string, diagnostic io.Writer) int {
	fs := flag.NewFlagSet("genesis-lab-agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var disposable bool
	var guard, key, address, laneOrigin string
	fs.StringVar(&laneOrigin, "lane-api-base", "", "actual published API loopback origin for on-host samples")
	fs.BoolVar(&disposable, "disposable-lab", false, "explicit dedicated Linux VM acknowledgement")
	fs.StringVar(&guard, "guard", "", "private pinned guard JSON")
	fs.StringVar(&key, "key-file", "", "private synthetic lab bridge credential")
	fs.StringVar(&address, "listen", "127.0.0.1:19091", "literal loopback listener")
	if fs.Parse(args) != nil || fs.NArg() != 0 || !disposable || guard == "" || key == "" {
		fmt.Fprintln(diagnostic, "lab_agent_invocation_refused")
		return 2
	}
	if _, err := genesis.ObserverBase("http://" + address); err != nil {
		fmt.Fprintln(diagnostic, "lab_agent_listener_refused")
		return 2
	}
	g, err := genesis.LoadLabGuard(guard)
	if err != nil {
		fmt.Fprintln(diagnostic, "lab_agent_guard_refused")
		return 2
	}
	credential, err := genesis.CredentialFile(key)
	if err != nil {
		fmt.Fprintln(diagnostic, "lab_agent_credential_refused")
		return 2
	}
	agent, err := genesis.NewLabAgent(g, credential)
	if err != nil {
		fmt.Fprintln(diagnostic, "lab_agent_host_refused")
		return 2
	}
	defer agent.Close()
	if laneOrigin == "" {
		laneOrigin, err = genesis.HostLaneOrigin(guard)
		if err != nil {
			fmt.Fprintln(diagnostic, "lab_agent_host_lanes_refused")
			return 2
		}
	}
	if laneOrigin != "" && agent.EnableHostLanes(laneOrigin) != nil {
		fmt.Fprintln(diagnostic, "lab_agent_host_lanes_refused")
		return 2
	}
	if genesis.ServeLab(ctx, address, agent) != nil {
		fmt.Fprintln(diagnostic, "lab_agent_server_failed")
		return 1
	}
	return 0
}
