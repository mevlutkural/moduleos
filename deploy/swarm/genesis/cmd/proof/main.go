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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(status)
}
func run(ctx context.Context, args []string, out, diagnostic io.Writer) int {
	f := flag.NewFlagSet("genesis-proof", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var mode, source, directory, subject, candidate, assurance, amd64, arm64, trust, key, guard, base, output, scanner, target string
	var build genesis.ExpectedBuild
	f.StringVar(&build.Commit, "expected-source", "", "frozen public revision")
	f.StringVar(&build.Version, "expected-version", "", "frozen candidate version")
	f.StringVar(&build.BuildDate, "expected-build-date", "", "frozen UTC build date")
	f.StringVar(&mode, "mode", "", "stage, sign-candidate, capture-native, capture-govuln, sign-assurance, assemble, verify")
	f.StringVar(&source, "source", "", "regular input asset")
	f.StringVar(&directory, "directory", "", "private content-addressed store")
	f.StringVar(&subject, "subject", "", "private typed candidate subject")
	f.StringVar(&candidate, "candidate", "", "signed candidate envelope")
	f.StringVar(&assurance, "assurance", "", "typed raw-report subject, or signed assurance for assembly")
	f.StringVar(&amd64, "native-amd64", "", "actual signed native amd64 envelope; required for an amd64 guard")
	f.StringVar(&arm64, "native-arm64", "", "actual signed native arm64 envelope; required for an arm64 guard")
	f.StringVar(&trust, "trust", "", "independently pinned private trust file")
	f.StringVar(&key, "signing-key", "", "role-specific private signing key file")
	f.StringVar(&guard, "guard", "", "frozen private lab guard")
	f.StringVar(&base, "api-base", "", "actual native guest loopback origin")
	f.StringVar(&output, "output", "", "new private envelope or bundle")
	f.StringVar(&scanner, "scanner", "", "actual local govulncheck v1.1.4 binary")
	f.StringVar(&target, "target", "", "linux/amd64 or linux/arm64, the image platform to scan for")
	refuse := func() int { fmt.Fprintln(diagnostic, "candidate_proof_invalid"); return 2 }
	if f.Parse(args) != nil || f.NArg() != 0 || ctx == nil || ctx.Err() != nil {
		return refuse()
	}
	var env genesis.ProofEnvelope
	var err error
	var result any
	switch mode {
	case "keygen":
		public, e := genesis.GenerateProofKey(output)
		err = e
		result = map[string]string{"schema": genesis.ProofVersion, "public": public}
	case "stage":
		result, err = genesis.StageProofAsset(source, directory)
	case "capture-govuln":
		switch {
		case subject == "" && candidate != "" && trust != "":
			result, err = genesis.CaptureGovulncheck(ctx, candidate, trust, scanner, directory, genesis.Platform(target))
		case subject != "" && candidate == "" && trust == "":
			result, err = genesis.CaptureGovulncheckFromSubject(ctx, subject, scanner, directory, genesis.Platform(target))
		default:
			return refuse()
		}
	case "sign-candidate":
		env, err = genesis.SignCandidateProof(subject, trust, key)
	case "capture-native":
		env, err = genesis.CaptureNativeSmoke(ctx, guard, candidate, trust, key, base)
	case "sign-assurance":
		env, err = genesis.SignAssuranceProof(assurance, candidate, trust, key, time.Now())
	case "assemble":
		result, err = genesis.AssembleCandidateBundle(candidate, amd64, arm64, assurance, trust, guard, output, time.Now())
	case "verify":
		g, e := genesis.LoadLabGuard(guard)
		if e != nil {
			return refuse()
		}
		v, e := genesis.VerifyCandidateBundle(candidate, trust, g, build, time.Now())
		if e != nil {
			return refuse()
		}
		result = map[string]string{"schema": genesis.ProofVersion, "end": "candidate_verified_not_qualified", "digest": v.Digest, "platform": string(g.Platform)}
	default:
		return refuse()
	}
	if err != nil {
		return refuse()
	}
	if mode == "sign-candidate" || mode == "capture-native" || mode == "sign-assurance" {
		if genesis.WriteProofEnvelope(output, env) != nil {
			return refuse()
		}
		result = map[string]string{"schema": genesis.ProofVersion, "end": "proof_written_not_qualified"}
	}
	if json.NewEncoder(out).Encode(result) != nil {
		return 1
	}
	return 0
}
