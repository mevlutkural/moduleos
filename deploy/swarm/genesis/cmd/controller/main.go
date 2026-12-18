package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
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
	fs := flag.NewFlagSet("genesis-controller", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o genesis.ControllerOptions
	var mode, platform, keyFile, output, guard, labBase, labKey, bundle, checkpoints string
	var witnessBase, witnessKey, rotationKey, proofTrust string
	var rehearsalEvidence, rehearsalGuard, rehearsalBundle, interrupted string
	fs.StringVar(&interrupted, "recover-evidence", "", "transcript of the interrupted run, for recover mode only")
	fs.StringVar(&rehearsalBundle, "rehearsal-bundle", "", "original frozen proof bundle if security metadata was refreshed")
	fs.StringVar(&rehearsalEvidence, "rehearsal-evidence", "", "complete verified prior full-rehearsal evidence")
	fs.StringVar(&rehearsalGuard, "rehearsal-guard", "", "private frozen guard of the prior rehearsal")
	var single, onHost bool
	fs.BoolVar(&onHost, "on-host-lanes", false, "require signed API lane measurements from the native agent")
	var keyFD int
	fs.StringVar(&mode, "mode", "preflight", "preflight, one-hour, rehearsal, fast-rehearsal, full-rehearsal, campaign or recover")
	fs.BoolVar(&o.Disposable, "disposable-rehearsal", false, "acknowledge trusted dedicated disposable lab")
	fs.BoolVar(&o.Disposable, "disposable-lab", false, "acknowledge the dedicated campaign lab")
	fs.StringVar(&o.BaseURL, "base-url", "", "literal loopback HTTP tunnel origin")
	fs.StringVar(&platform, "target-platform", "", "linux/amd64 or linux/arm64 declaration")
	fs.StringVar(&o.Expected.Commit, "expected-source", "", "full expected source SHA")
	fs.StringVar(&o.Expected.Version, "expected-version", "", "expected build version")
	fs.StringVar(&o.Expected.BuildDate, "expected-build-date", "", "expected UTC build date")
	fs.StringVar(&o.CandidateManifest, "candidate-manifest", "", "declared platform-specific digest")
	fs.StringVar(&o.FixtureImage, "fixture-image", "", "prepared digest-pinned fixture A")
	fs.StringVar(&keyFile, "key-file", "", "private regular controller key file")
	fs.IntVar(&keyFD, "key-fd", -1, "read-only inherited regular FD at offset zero")
	fs.StringVar(&output, "output", "", "new private evidence JSONL file; existing paths refused")
	fs.DurationVar(&o.Duration, "duration", 3*time.Minute, "rehearsal duration, 30s through 30m")
	fs.DurationVar(&o.RequestTimeout, "request-timeout", 3*time.Second, "bounded HTTP request/header timeout, at most 10s")
	fs.StringVar(&guard, "lab-guard", "", "private pinned lab guard")
	fs.StringVar(&labBase, "lab-base", "", "literal loopback lab bridge origin")
	fs.StringVar(&labKey, "bridge-key-file", "", "separate private bridge key")
	fs.StringVar(&bundle, "candidate-bundle", "", "private signed artifact/native proof bundle")
	fs.StringVar(&checkpoints, "checkpoint-journal", "", "private independent checkpoint interface configuration")
	fs.StringVar(&witnessBase, "witness-base", "", "literal external witness loopback origin")
	fs.StringVar(&witnessKey, "witness-key-file", "", "separate private external witness credential")
	fs.StringVar(&rotationKey, "rotation-key-file", "", "private next synthetic API key")
	fs.StringVar(&proofTrust, "proof-trust", "", "independently pinned candidate attestation trust")
	fs.BoolVar(&single, "single-controller", false, "acknowledge exclusive controller and maintenance ownership")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		fmt.Fprintln(diagnostic, "controller_configuration_invalid")
		return 2
	}
	if (mode == "recover") != (interrupted != "") {
		fmt.Fprintln(diagnostic, "controller_configuration_invalid")
		return 2
	}
	if mode == "recover" {
		return recoverRun(ctx, genesis.RecoveryOptions{Expected: o.Expected, APIBase: o.BaseURL, LabBase: labBase}, interrupted, guard, keyFile, labKey, rotationKey, out, diagnostic)
	}
	o.Mode = genesis.ControllerMode(mode)
	if o.Mode.Integrated() {
		durationSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "duration" {
				durationSet = true
			}
		})
		if durationSet {
			fmt.Fprintln(diagnostic, "controller_fixed_schedule_required")
			return 2
		}
	}
	if o.Mode == genesis.ControllerPreflight || o.Mode.Integrated() {
		o.Campaign = &genesis.CampaignInputs{RehearsalEvidence: rehearsalEvidence, RehearsalGuard: rehearsalGuard, RehearsalBundle: rehearsalBundle, OnHostLanes: onHost}
		return runFull(ctx, o, platform, keyFile, keyFD, guard, labBase, labKey, bundle, checkpoints, single, output, witnessBase, witnessKey, rotationKey, proofTrust, out, diagnostic)
	}
	if o.Mode != genesis.ControllerRehearsal || !o.Disposable || output == "" || (keyFile == "") == (keyFD < 0) {
		fmt.Fprintln(diagnostic, "controller_configuration_invalid")
		return 2
	}
	var err error
	if keyFile != "" {
		o.Credential, err = genesis.CredentialFile(keyFile)
	} else {
		o.Credential, err = genesis.CredentialFD(keyFD)
	}
	if err != nil {
		fmt.Fprintln(diagnostic, "controller_credential_invalid")
		return 2
	}
	o.TargetPlatform = genesis.Platform(platform)
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		fmt.Fprintln(diagnostic, "controller_output_refused")
		return 2
	}
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		fmt.Fprintln(diagnostic, "controller_output_failed")
		return 1
	}
	r := genesis.RunController(ctx, o, f)
	syncErr, closeErr := f.Sync(), f.Close()
	if syncErr != nil || closeErr != nil {
		r.End = "output_failed"
	}
	if json.NewEncoder(out).Encode(r) != nil {
		return 1
	}
	if r.End == "configuration_invalid" {
		return 2
	}
	if r.End != "rehearsal_completed" {
		return 1
	}
	return 0 // only shortened rehearsal observations, never qualification
}

// recoverRun removes what an interrupted run recorded as its own. Exit 0 means
// nothing of that run remains; it says nothing about qualification.
func recoverRun(ctx context.Context, o genesis.RecoveryOptions, evidence, guard, key, labKey, rotationKey string, out, diagnostic io.Writer) int {
	refuse := func() int { fmt.Fprintln(diagnostic, "controller_configuration_invalid"); return 2 }
	var err error
	if o.Guard, err = genesis.LoadLabGuard(guard); err != nil {
		return refuse()
	}
	if o.APIKey, err = genesis.CredentialFile(key); err != nil {
		return refuse()
	}
	if o.LabKey, err = genesis.CredentialFile(labKey); err != nil {
		return refuse()
	}
	if o.RotateKey, err = genesis.CredentialFile(rotationKey); err != nil {
		return refuse()
	}
	input, err := genesis.OpenRecoveryEvidence(evidence)
	if errors.Is(err, genesis.ErrEvidenceHeld) {
		fmt.Fprintln(diagnostic, "controller_still_running")
		return 2
	}
	if err != nil {
		return refuse()
	}
	defer input.Close()
	o.Evidence = input
	r := genesis.RecoverCampaign(ctx, o)
	if json.NewEncoder(out).Encode(r) != nil {
		return 1
	}
	switch r.End {
	case "recovered", "already_clean":
		return 0
	case "configuration_invalid", "recovery_evidence_invalid":
		return 2
	}
	return 1
}

type durableCampaignFile struct{ f *os.File }

func (w durableCampaignFile) EvidenceID() string { return genesis.EvidenceID(w.f) }

func (w durableCampaignFile) CampaignReader() (io.ReadSeeker, error) {
	if e := w.f.Sync(); e != nil {
		return nil, e
	}
	_, e := w.f.Seek(0, io.SeekStart)
	return w.f, e
}

// The reader sees either the previous complete JSON document or the new one.
func (w durableCampaignFile) CampaignProgress(p genesis.CampaignProgress) error {
	dir := filepath.Dir(w.f.Name())
	f, err := os.CreateTemp(dir, ".genesis-progress-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(p)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "progress.json"))
}

func (w durableCampaignFile) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if err == nil {
		err = w.f.Sync()
	}
	return n, err
}

func runFull(ctx context.Context, o genesis.ControllerOptions, platform, key string, keyFD int, guard, labBase, labKey, bundle, checkpoints string, single bool, output, witnessBase, witnessKey, rotationKey, proofTrust string, out, diagnostic io.Writer) int {
	o.TargetPlatform = genesis.Platform(platform)
	i := &genesis.CampaignInputs{LabBase: labBase, SingleController: single, CandidateBundle: bundle, CheckpointJournal: checkpoints}
	if o.Campaign != nil {
		i.OnHostLanes = o.Campaign.OnHostLanes
		i.RehearsalEvidence = o.Campaign.RehearsalEvidence
		i.RehearsalGuard = o.Campaign.RehearsalGuard
		i.RehearsalBundle = o.Campaign.RehearsalBundle
	}
	o.Campaign = i
	i.WitnessBase = witnessBase
	i.ProofTrust = proofTrust
	refuse := func() int { fmt.Fprintln(diagnostic, "controller_configuration_invalid"); return 2 }
	var err error
	if key != "" && keyFD >= 0 {
		return refuse()
	}
	if key != "" {
		o.Credential, err = genesis.CredentialFile(key)
		if err != nil {
			return refuse()
		}
	} else if keyFD >= 0 {
		o.Credential, err = genesis.CredentialFD(keyFD)
		if err != nil {
			return refuse()
		}
	}
	if guard != "" {
		i.Guard, err = genesis.LoadLabGuard(guard)
		if err != nil {
			return refuse()
		}
	}
	if labKey != "" {
		i.LabKey, err = genesis.CredentialFile(labKey)
		if err != nil {
			return refuse()
		}
	}
	if witnessKey != "" {
		i.WitnessKey, err = genesis.CredentialFile(witnessKey)
		if err != nil {
			return refuse()
		}
	}
	if rotationKey != "" {
		i.RotationKey, err = genesis.CredentialFile(rotationKey)
		if err != nil {
			return refuse()
		}
	}
	r := genesis.CampaignPreflight(ctx, o)
	if o.Mode == genesis.ControllerPreflight || preflightStatus(r) != 0 {
		if json.NewEncoder(out).Encode(r) != nil {
			return 1
		}
		return preflightStatus(r)
	}
	if output == "" || filepath.Base(output) == "progress.json" { // the name of the progress file
		return refuse()
	}
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		fmt.Fprintln(diagnostic, "controller_output_refused")
		return 2
	}
	if f.Chmod(0600) != nil {
		f.Close()
		fmt.Fprintln(diagnostic, "controller_output_failed")
		return 1
	}
	if genesis.LockEvidence(f) != nil {
		f.Close()
		fmt.Fprintln(diagnostic, "controller_output_failed")
		return 1
	}
	result := genesis.RunCampaign(ctx, o, durableCampaignFile{f})
	syncErr, closeErr := f.Sync(), f.Close()
	if syncErr != nil || closeErr != nil {
		result.End = "output_failed"
	}
	if json.NewEncoder(out).Encode(result) != nil {
		return 1
	}
	if result.End != "full_rehearsal_verified_not_qualified" && result.End != "fast_rehearsal_verified_not_qualified" && result.End != "one_hour_verified_not_release_approval" && result.End != "campaign_verified_not_release_approval" {
		return 1
	}
	return 0 // collection/rehearsal completion only; never release qualification
}

func preflightStatus(r genesis.CampaignReadiness) int {
	if len(r.MissingHooks) > 0 || len(r.MissingGates) > 0 || len(r.MissingInputs) > 0 || r.End != "ready" {
		return 2
	}
	return 0
}
