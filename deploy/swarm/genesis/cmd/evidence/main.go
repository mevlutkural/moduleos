package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mevlutkural/moduleos/deploy/swarm/genesis"
)

func main() { os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr)) }
func run(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	f := flag.NewFlagSet("genesis-evidence", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var guard, path, mode string
	var bundle, trust string
	var gate bool
	f.BoolVar(&gate, "gate", false, "report complete verification and running rubric diagnostics")
	f.StringVar(&bundle, "candidate-bundle", "", "exact signed candidate bundle; enables complete verification")
	f.StringVar(&trust, "proof-trust", "", "independently pinned candidate trust")
	f.StringVar(&guard, "guard", "", "private independently pinned guard")
	f.StringVar(&path, "evidence", "", "integrated JSONL transcript")
	f.StringVar(&mode, "mode", "", "one-hour, fast-rehearsal, full-rehearsal or campaign")
	refuse := func() int { fmt.Fprintln(diagnostic, "evidence_configuration_invalid"); return 2 }
	if f.Parse(args) != nil || f.NArg() != 0 || ctx == nil || ctx.Err() != nil || guard == "" || path == "" || !genesis.ControllerMode(mode).Integrated() {
		return refuse()
	}
	if (bundle == "") != (trust == "") {
		return refuse()
	}
	if bundle != "" {
		var err error
		bundle, err = filepath.Abs(bundle)
		if err != nil {
			return refuse()
		}
		trust, err = filepath.Abs(trust)
		if err != nil {
			return refuse()
		}
	}
	g, e := genesis.LoadLabGuard(guard)
	if e != nil {
		return refuse()
	}
	input, e := os.Open(path)
	if e != nil {
		return refuse()
	}
	defer input.Close()
	s, e := input.Stat()
	if e != nil || !s.Mode().IsRegular() || s.Size() > genesis.MaxCampaignEvidence {
		return refuse()
	}
	if gate {
		result := genesis.CheckCampaignGate(io.NewSectionReader(input, 0, s.Size()), g, genesis.ControllerMode(mode), bundle, trust)
		if json.NewEncoder(out).Encode(result) != nil {
			return 2
		}
		switch result.Status {
		case "pass":
			return 0
		case "incomplete":
			return 3
		default:
			return 1
		}
	}
	var r genesis.CampaignEvidenceResult
	if bundle == "" {
		r = genesis.VerifyCampaignEvidence(input, g, genesis.ControllerMode(mode))
	} else {
		r = genesis.VerifyCompleteCampaignEvidence(input, g, genesis.ControllerMode(mode), bundle, trust)
	}
	if json.NewEncoder(out).Encode(r) != nil {
		return 1
	}
	if r.End != "transcript_integrity_verified_not_qualified" && r.End != "full_rehearsal_verified_not_qualified" && r.End != "fast_rehearsal_verified_not_qualified" && r.End != "one_hour_verified_not_release_approval" && r.End != "campaign_verified_not_release_approval" {
		return 1
	}
	return 0 // transcript integrity only; never qualification or release approval
}
