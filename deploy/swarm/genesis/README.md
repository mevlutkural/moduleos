# Genesis qualification harness

This is the guarded external harness for [Genesis #65](https://github.com/mevlutkural/moduleos/issues/65).
Implementation, unit tests and cross-compilation are **not a completed live
rehearsal, native smoke or one-hour result**. No genuine candidate proofs or live
qualification evidence are distributed with this directory. The old
reconciler soak and short [8C operations suite](../operations/README.md) cannot
be relabelled as Genesis evidence.

The release gate is `--mode one-hour`: one complete run of at least 3,600
seconds on each architecture, linux/arm64 first and linux/amd64 after it passes.
The runs are independent. `campaign` (24 hours) is an optional endurance run and
does not gate a release. No 24-hour run has passed.

## Entry points and acceptance boundaries

| Command | Effect / outcome |
| --- | --- |
| `cmd/observer` | Bounded public HTTP probes only; short rehearsal, never qualification. |
| `cmd/replay` | One actual upstream-202/downstream-EOF replay case; retains its API fixture. |
| `cmd/scenarios` | Runtime, H2 and SSE subset against an explicit disposable lab; never qualification. |
| `cmd/proof` | Stage/hash assets, role-specific signing, actual native smoke capture, bundle verification. No build/pull/provisioning. |
| `cmd/lab-agent` | Scoped Linux guest observations and typed fault actions on the pinned local Unix Engine. |
| `cmd/witness` | Separate process with its own journal, clock, signatures, checkpoints and reversal watchdog. |
| `cmd/controller` | One integrated engine for preflight, the one-hour run, rehearsals, the optional campaign, and `recover` after an interrupted run. |
| `cmd/evidence` | Offline integrity or complete proof verification, with running gate diagnostics via `--gate`. |

There is no force-ready flag, arbitrary shell hook, public mock backend,
imported elapsed counter, append/resume or stitching mode. Production code,
8C safety gates and CI are not changed by the harness.

All HTTP clients accept only literal `http://127.0.0.1:PORT` or
`http://[::1]:PORT`, with a canonical explicit port. No remote hostname,
userinfo, custom path, query or fragment is accepted. Proxy environment,
redirects, cookies and automatic compression are disabled. Establish trusted
loopback-only SSH forwards separately; none of these tools runs SSH.

Credentials come from private regular files (or the short tools' read-only
inherited regular-file FD). Final links, hardlinks, non-owner/group-readable
files, oversized/invalid credentials, writable or consumed FDs are refused.
Never put plaintext keys in argv, environment, output or Git. File-path
variables in the examples designate paths, not key values. Protect private
parent directories and do not publish guards, keys or journals.

## One-hour release run

`one-hour` qualifies by itself and needs no prior rehearsal. It opens with a
19-minute steady window, runs the fault cases one at a time with the event-driven
schedule described below for `fast-rehearsal`, and closes with a 19-minute steady
window. If the cases finish early, the closing window is extended until the run
reaches 3,600 seconds. Thresholds, case order, deadlines and recovery budgets
are the same as in the other integrated modes.

| | linux/arm64 | linux/amd64 |
| --- | --- | --- |
| Controller, witness, evidence | Machine hosting the local VM | The target, as systemd services |
| Network between them and the target | Local VM forward | Target loopback only |
| Cases | All | All except target reboot |

The placement is not a choice. The guard sets `faults.controller_on_target` for
amd64 only, the manifest records `controller_on_target` and
`omitted_scenarios`, and the reader refuses any other combination. The omitted
reboot appears in the controller and reader results. It is never counted as
completed or passed; reboot recovery is verified on arm64 only.

On amd64 the controller and witness refuse to run outside
`moduleos-genesis-controller.service` and `moduleos-genesis-witness.service`.
[`systemd/`](systemd) holds these units. They do not depend on an operator
login or on `docker.service`, which one case stops. An operator connection only
starts the run and collects the result. Both processes share the target's
clock and kernel, so the amd64 witness is a separate process and journal, not an
external one, and its signing key is on the target. Use a disposable host.

Successful evidence ends `one_hour_verified_not_release_approval` with
qualification `one_hour_pass`.

### If the controller stops

Three layers remove an active fault: the controller's own cleanup on SIGTERM;
the witness, which reverses the fault when it is stopped or when the lease
expires; and the lease timer inside the agent, which then also removes the unused
copy, Secret or relay of that fault. On amd64 `ExecStopPost=` stops the
witness after every controller exit, including SIGKILL, and `OnFailure=` starts
`moduleos-genesis-recover.service`.

That unit runs `controller --mode recover --recover-evidence TRANSCRIPT` with the
same guard, key and origin flags as the run. It reads the durable part of the
interrupted transcript, takes the agent's lease over so the old controller can
no longer act or start a fault, and checks or finishes the reversal. It then waits
until the running control-plane task uses its original mounts, and removes the
volume copy or Secret of an aborted fault.

The transcript must be the original private file, not a copy. The controller locks it
while it runs, so recovery refuses with `controller_still_running` until that process
is gone. Each line carries a MAC under the lab key, so recovery also refuses an
edited transcript and one from an older harness.
Recovery deletes an application or project only if its UUID matches a create response in
that transcript. A name with an intent but no recorded response stays under
`unresolved` if the resource exists, for example when the controller died between the
request and the answer. Check such a resource yourself before you delete it. The API
deletes a project by name only, so do not use the run's project names for anything
else. Recovery can be
repeated. `recovered` or `already_clean` exit 0; `incomplete` lists what is left.
Recovery cleans the target. It never completes or qualifies a run: start again
with a fresh guard and run ID.

## Integrated schedule, workload and evidence

The optional `campaign` uses 86,400 continuous external monotonic seconds and all 17 ordered
reservations: bind marker; early baseline; H2; SSE; socket; Engine; registry;
observer path; ingress; response-loss replay; crash; graceful shutdown; bounded
ENOSPC; restore; rotation; reboot/marker; late baseline.

`full-rehearsal` uses the **same engine and all cases**. It removes quiet gaps
but retains each original request/convergence/fault/reversal budget, plus one
second between reservations (roughly three hours). It never counts as 24 hours.
`fast-rehearsal` preserves the same scenarios, order, individual deadlines,
recovery budgets and numeric gates. Collection opens with ten steady minutes.
The next case becomes eligible one second after the previous case's recorded
completion, rounded up to a whole second. The last completion fixes the
beginning of a ten-minute closing steady window by the same rule. Both steady
windows carry the full five-read-per-second burst. Nominal lane slots remain
absolute and gaps are recorded at their original slots. The manifest binds the
maximum schedule, the signed event chunks bind actual case boundaries and the
final window, and the independent witness signs the exact collection duration.
The complete reader derives the expected observations and hourly checkpoints
from this schedule. An elapsed interval of 30 minutes with the same process
still exercises the existing process-interval growth check. A shorter run can
have fewer such intervals. The 24-hour campaign exercises its own full
duration and longer resource windows.

All integrated modes reject `--duration`. The short `rehearsal` accepts 30s–30m.
With v15's roughly 21 minutes of actual case work, expect about 41–42 minutes
of fast collection. Fixture preparation, cleanup, staging and production
return have separate bounds.

Preparation creates four new run-owned projects and twelve converged apps;
adversarial cases add separate fixtures. Workload is one authenticated read/s,
public live/ready/version plus two serving canaries and resource samples every
5s, one safe rotating mutation/minute and two sustained SSE consumers. Two fixed
ten-minute bursts use five reads/s. Campaign offsets remain absolute: late or
busy lanes produce recorded gaps, not shifted deadlines or catch-up bursts.
Clock suspension/discontinuity invalidates, rather than repairing, a run.

The evaluator retains the #65 thresholds: >=99.5% scheduled observations,
<=30s unexplained gap, >=99.9% normal success **per endpoint**, read/mutation p95
<=250/750ms, lifecycle/deployment convergence <=120/300s; recovery <=120/180/300s
by case, reboot from its command; SSE slot reuse <=30s. Resources include CPU,
RSS, FDs, disk/free, DB/WAL, restarts and OOM. Equal early/late windows and
individual uninterrupted process intervals are checked; planned restarts cannot
hide unbounded growth. RSS/FD growth uses max(20%,32MiB) / max(20%,8FDs).
OOM covers the running control-plane container and every retained container of
the same service, so a task replaced between two samples cannot hide a kill. A
kill retained from before the run also counts; start on a fresh service.
Every accepted scale keeps its own 120-second deadline: a mutation freeze and the
end of the collection wait for it, and the offline reader requires an observation
within it.
Only predeclared case-specific impairments have exclusions. Actual errors,
failed injections, ambiguous acceptance, OOM, identity loss, unknown effects and
cleanup failure are not silently reclassified as healthy.

The v2 semantic rubric distinguishes relay setup and restoration of the direct
socket mount from the same-process socket outage. Each bounded task-turnover
window is linked to the signed native lease, command and observed replacement;
the reader derives attribution from each observation's exact monotonic
transport-completion timestamp, without concurrent runtime turnover tags.
Capture precedes evidence
callbacks and each public probe is stamped separately. Serving
canaries remain in scope. Intentionally frozen minute-mutation slots are
recorded on schedule as `maintenance_paused` (no request, acknowledgement or
generation change), not backfilled as successes. The manifest binds the actual
request timeout; the reader applies the same slot deadline. Gaps are checked
outside the proved windows rather than excusing a whole gap at its endpoint.
Only a committed reboot with
unchanged before/after state advances the expected boot epoch. A complete
nonretryable SSE `invalid_log_stream`, malformed framing, OOM, unknown process
or unaccounted gap still fails. SSE failure diagnostics are fixed categories,
never raw frames or error payloads. Historical failed evidence is not repaired
or qualified by these changes; new harness bytes require a new frozen proof.

The live per-case oracle and complete offline reader interpret actual typed
observations independently of hook check/pass summaries:

- HTTP status, incarnation/generation ETags, body/key hashes, acknowledgement,
  deployment ID/status/resolved image, complete history and rollback source.
  Secret/env/body/raw header text is never serialized. Network latency excludes
  evidence fsync overhead.
- Signed request targets plus actual Engine service/task/container/image/spec,
  process/boot, desired/running replica and marker observations. Marker is
  flushed once; rollout, rollback and reboot must read the same existing bytes
  from the same mount. Application rollback does not rewind app-owned data.
- Actual configuration is hashed from the closed public config-key inventory
  (including prefixed aliases), never arbitrary environment. Literal API keys
  are refused rather than hashed. The target's native smoke, preflight and all
  signed runtime observations must agree. Changed configuration cannot reuse a
  prior rehearsal; planned volume/secret replacement does not change env values.
- Actual SSE admission, rate-limit, cancellation, server end and slot reuse
  records, including a non-draining client. No raw log frame enters evidence.
- Scoped signed native injection/reversal/commit, independent signed watchdog
  arm/release, unchanged before/after intent/history/runtime snapshots, and
  separately observed public/direct/ingress health.
- Registry outage requires an uncached C image, terminal failed deployment,
  verified dependency restoration, original-command replay with an unchanged
  terminal record, then a distinct command/ID and observed successful C runtime.
- Response loss requires actual upstream 202 before a zero-byte client EOF,
  original ETag/key/body replay, one durable deployment and generation movement,
  then real runtime convergence. Accidental pre-acceptance failure is invalid.

The external JSONL records canonical lines with sequence/hash chain, real
elapsed/scheduled times, safe numeric samples and typed receipts. Each CLI write
is fsynced before another effect. Case folds bind the complete normalized
observation transcript; hourly witness signatures bind exact byte ranges.
The witness must survive guest reboot and cannot resume/restart its journal.
Watchdog intervention invalidates a campaign even if the target recovers.

Limits: 500,000 rows / 512MiB total, 64KiB/line, 32MiB unanchored chunk,
4,096 observations per case. HTTP headers <=8KiB, ordinary bodies <=64KiB,
public bodies <=16KiB, SSE lines <=8KiB and each stream <=64MiB. Requests,
case windows, cancellation/drain and cleanup are bounded. Interfaces accepting an
arbitrary `io.Reader`/`io.Writer` cannot impose a deadline on blocking caller I/O;
full public execution therefore requires a durable rereadable regular evidence
file. A controller/output/host failure is INVALID; a witnessed product or
cleanup assertion is FAIL. Preserve both when an incomplete record also
contains a product failure.

## Dedicated native lab and reversal safety

Use only an explicitly authorized disposable **native Linux** guest, never the
shared desktop Engine or production/customer data. The agent requires root,
the fixed dedicated guest name, pinned machine hash, exact Engine ID, single
ready Swarm manager, actual control service/image/source/config and volume
identity. It refuses rootless/userns/desktop/container hosts and unknown
operations. There is no RPC-provided path, command, PID, signal or resource ID.

A private `LabGuard` freezes:

- schema `genesis-lab-v1`, fresh `genesis-` +16 hex run ID, linux/amd64 or
  linux/arm64; exact source, candidate manifest/config and A/B manifest/configs;
- actual Engine/control service, configured allowed app-data root and distinct
  persistent 0700 state directory; effective SSE global/per-app limits;
- `native_host`: name `moduleos-genesis-lab`, SHA256(trimmed machine-id),
  data-volume SHA256(Name|CreatedAt|Mountpoint);
- `faults`: actual run-owned registry/container/config, distinct uncached C,
  unmanaged run-labelled ingress service, fixed canary origins/Host/body;
  ordinary local data volume, bounded ext4 mount, schema; next synthetic key
  file/fingerprint; distinct agent/witness signing keys; fixed supervised agent
  unit `moduleos-genesis-agent.service`.

Use the exported types as the exact JSON schema; omissions/unknown/null/duplicate
fields fail closed. Guards must be current-user/root-owned mode-0600,
single-link regular files. State and app-root path components must be real,
non-overlapping directories. State must not be ephemeral /run, /tmp or /dev/shm.
The agent's exclusive writer lock and persistent one-shot ledger prevent a
second controller or replay of an uncertain mutation. Read-only continuity
across a planned interruption does not authorize retrying an ambiguous write.

The marker subtree is created only for the fresh run, owned by fixture UID
65532. Marker writes/readbacks use fixed fixture commands in positively
identified containers, never arbitrary host writes. Fixtures A/B in
`fixture/` (variants a/b, plus uncached registry variant c) are distinct from the old 8C log-only image; pin manifest/config and
variant, keep their common marker format, and do not reseed on restart.

Native effects:

- Socket loss cuts only ModuleOS's own Unix relay. Verify the actual replacement
  task mount and ready baseline before cutting; same-process recovery precedes
  separately bounded direct-mount restoration. Preserve DB volume and readonly
  socket flag.
- Engine stop/start and target-only reboot use fixed bounded systemd actions.
  The agent unit must be enabled/supervised through reboot. No host/other guest
  network, Engine, filesystem or system setting is touched.
- Disk pressure operates on a separately mounted **64–512MiB ext4 filesystem**
  at the verified local data-volume path, distinct from guest root/journal. A
  normal volume on root is refused. Pressure removal checks its exact owned
  inode. Recovery also runs readonly SQLite integrity/FK/schema checks.
- Restore stops the sole writer, copies to a distinct run-owned volume, checks
  hashes/SQLite/schema and the source's preservation, then actual task mount
  plus retained API/desired/history/runtime state. It never restores over source.
- Rotation deliberately interrupts the management API using one replacement
  secret. Actual new-key 200 and old-key 401 are required; no dual credentials,
  hot reload or product feature is added.
- Cleanup is UUID/immutable-owner scoped. Unknown acceptance/foreign identity
  stops deletion. Both suite failure and cleanup failure remain visible.
  The active restored volume and rotated secret are deliberately retained system
  fixtures, not secretly destroyed.

Except for the on-target amd64 one-hour run described above, the witness is a
separate external process with separate credential/signing key,
fresh persistent locked journal and its own supervised reconnecting forwarded
agent origin (different from the controller's agent-forward origin). Its signed
challenge checks actual placement, scope and collector hash. Both its journal
and the controller evidence stay outside the target.

## Exact candidate proof

`genesis-candidate-proof-v1` uses role-pinned Ed25519 [DSSE PAE](https://github.com/dsse-lf/dsse/blob/master/protocol.md),
not a key embedded in an untrusted bundle. Private `ProofTrust` pins source,
builder HTTPS identity and these distinct roles: candidate, assurance, and
native-linux/amd64 and/or native-linux/arm64. A run needs a native proof for its
own architecture; a proof for the other one is optional and checked if present. Each native role pins its actual
machine-id hash. Agent and witness use two further distinct keys. Keys are
never accepted solely because their IDs appear in an envelope.

A signed `CandidateProof` binds a non-dev build version/source/UTC date, exact
OCI index, both platform manifests/configs/layers, source-archive checksum,
separate frozen harness-source archive, agent/witness observation keys and eight executable hashes: external controller,
external witness, and controller, witness for linux/amd64, plus
agent-linux/{amd64,arm64} and native-linux/{amd64,arm64}.
Build once after review and freeze these bytes. Rebuilding the harness changes
the subject and requires a new proof/prova.

The current distribution is explicitly `oci-images`: opaque additional
standalone assets are refused. Shipping standalone binaries requires their
own native-startup/provenance adapter; a file checksum is not that proof.
This is a declared verification boundary, not a claim that binaries are covered.

Every asset lives beside the envelopes as `sha256-<64hex>`. Readers recompute
size/hash, reject final symlinks/nonregular/replaced files and bound each blob
to 512MiB / total unique bytes to 1GiB. OCI index and exact platform objects
are distinguished, never guessed from architecture strings or mutable tags.

`capture-native` is a real read-only collector on each pinned native Linux
host: actual Go/kernel/Engine architecture, dedicated host/Engine/service/task/
container/config/source/repository digest, actual published API port and three
rounds of live/ready/version. It refuses wrong architecture/emulation-visible
kernel mismatch, wrong collector, changed process/boot or incomplete responses.
No pull/build/start/signal occurs. There is **no generic native-proof signing
mode that accepts caller sample/pass declarations**.

The signed assurance envelope refers to actual raw reports:

- same-revision successful GitHub CI workflow identity;
- govulncheck source/symbol JSON with all maintained production and harness
  package roots, plus a content-bound `govuln_execution` receipt from the actual
  bounded collector (fixed `-json ./...`, tool hash/version, source, times,
  explicit successful exit, exact stdout hash/size). Raw JSONL alone has no
  completion marker and cannot prove a successful completed scan. No
  reachable/package-level finding; every module-only advisory must be
  explicitly disclosed and match actual findings;
- empty, non-null Gitleaks report;
- source and each image SPDX-2.3 inventory and notices; each described root
  package checksum binds to the source archive or exact manifest/config;
- both exact-image Trivy reports with typed OS/language vulnerability results,
  not license/config-only results; no HIGH/CRITICAL/UNKNOWN vulnerability;
- [SLSA v1](https://slsa.dev/provenance/v1) in-toto statement, pinned builder,
  source dependency, invocation/times and source/harness/tool/index/platform subject hashes.
  No SLSA level/certification is claimed.

The assurance date must be within 24h before the independent witness start
(<=5m future skew). Offline replay uses the signed actual start, not today's
wall clock. Recheck security again before release approval.
Readers validate content/binding; they do not magically prove raw reports were
honestly collected. Only sign genuinely executed tool output from the frozen
source/artifact, retaining invocation/exit evidence privately.

### Preparation commands (not a live campaign)

Create private, real directories first. Replace the uppercase path/metadata
placeholders from independently verified preparation, never values silently
learned as truth from the endpoint under test. From the public checkout:

```sh
env GOTOOLCHAIN=go1.26.12 go build -trimpath -buildvcs=false \
  -o "$GENESIS_BIN/controller" ./deploy/swarm/genesis/cmd/controller
env GOTOOLCHAIN=go1.26.12 go build -trimpath -buildvcs=false \
  -o "$GENESIS_BIN/witness" ./deploy/swarm/genesis/cmd/witness
env GOTOOLCHAIN=go1.26.12 go build -trimpath -buildvcs=false \
  -o "$GENESIS_BIN/proof" ./deploy/swarm/genesis/cmd/proof
env GOTOOLCHAIN=go1.26.12 GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -buildvcs=false -o "$GENESIS_BIN/agent-linux-arm64" \
  ./deploy/swarm/genesis/cmd/lab-agent
env GOTOOLCHAIN=go1.26.12 GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -buildvcs=false -o "$GENESIS_BIN/native-linux-arm64" \
  ./deploy/swarm/genesis/cmd/proof
```

Build the last two again with amd64 and corresponding output names; cross-build
is not native execution. Keep the exact tools with the candidate. Do not rebuild
them after their signed hashes are frozen.

Run the pinned, real govulncheck executable on a private snapshot extracted only
from the verified `source_archive` and `harness_source`. Archives must be tar or
tar.gz with repository-relative paths (no wrapper directory). Links, traversal,
duplicate files and device entries are refused; the harness may overlay only
`deploy/swarm/genesis/` and the two reviewed operations relay Go files. Each
archive is <=64 MiB, each file <=32 MiB, expanded input <=128 MiB. The collector
makes no VM/Engine call and runs a read-only scan with an eight-minute bound.
It validates metadata/hash on one nonblocking regular-file descriptor, copies
those exact scanner bytes into the protected snapshot, then executes that copy.
The execution receipt binds both archive hashes and the expanded content tree;
scan completion must precede assurance issuance and be fresh at witness start.
An arbitrary checkout's untracked files cannot enter this scan. The output
contains two asset references, not raw scanner output or paths. Scan both
shipped platforms with the build settings of the image: `--target linux/amd64` gives
`govulncheck` and `govuln_execution` in `AssuranceProof`, and `--target linux/arm64`
gives the two fields of `govulncheck_arm64`. A scan for the collecting host alone
would miss Linux-only code.

```sh
"$GENESIS_BIN/proof" --mode capture-govuln \
  --candidate "$GENESIS_PROOF_STORE/candidate.json" --trust "$GENESIS_TRUST" \
  --target linux/amd64 \
  --scanner "$GENESIS_GOVULNCHECK_1_1_4" --directory "$GENESIS_PROOF_STORE"
```

To collect before signing, pass `--subject "$GENESIS_SUBJECT"` in place of
`--candidate` and `--trust`. Keep the unsigned subject with its staged assets
in the private proof store. The collector checks the same candidate content
bindings, and assurance signing still requires a verified candidate signature.

As with every raw report, only sign output actually collected by the trusted
assurance role; this receipt is not remote attestation of an honest machine.
Missing completion, mismatched bytes or omitted scan roots refuse assembly.

The graceful-stream oracle records each remote end's controller UTC and the
agent-signed TERM request/stop times plus replacement observation time. An end
before TERM or after replacement cannot count; truncated EOF counts only for
actual chunked framing, never a declared fixed-length-body error. The lab and
controller clocks must agree for this cross-host correlation; ambiguity fails
closed. Overall duration, scheduling, timeouts and gap gates still use the
independent monotonic clocks, not these wall timestamps.

Archive the reviewed harness sources separately from the exact clean product
source archive. Include only the explicit public source paths, not temp/,
private keys, the worktree root or ignored evidence. Hash/stage both archives;
the build provenance must bind them and all eight tool binaries as subjects.

```sh
"$GENESIS_BIN/proof" --mode keygen --output "$GENESIS_NEW_PRIVATE_SIGNING_KEY"
"$GENESIS_BIN/proof" --mode stage --source "$GENESIS_RAW_ASSET" \
  --directory "$GENESIS_PROOF_STORE"
"$GENESIS_BIN/proof" --mode sign-candidate --subject "$GENESIS_SUBJECT" \
  --trust "$GENESIS_TRUST" --signing-key "$GENESIS_CANDIDATE_SIGNER" \
  --output "$GENESIS_PROOF_STORE/candidate.json"
```

Keygen prints only the public key, never the private key. Generate independent
role keys and pin public keys/machines through a trusted channel, not by copying
keys out of the bundle being verified. Stage each actual OCI/source/tool/report
blob and put its returned digest/size in the typed subject. Envelopes and assets
must share the same proof-store directory.

On each authorized native Linux host, after safely preparing the exact candidate
and transferring its signed envelope, trust and blobs, invoke that host's exact
frozen native collector as root with its own private smoke guard/key:

```sh
/opt/genesis/native-proof --mode capture-native \
  --guard /var/lib/moduleos-genesis/smoke-guard.json \
  --candidate /var/lib/moduleos-genesis/proof/candidate.json \
  --trust /var/lib/moduleos-genesis/proof/trust.json \
  --signing-key /var/lib/moduleos-genesis/native-signing.key \
  --api-base http://127.0.0.1:8080 \
  --output /var/lib/moduleos-genesis/proof/native.json
```

Those are example paths/port, not an instruction to use another host or infer
its guard. Transfer the native envelope to the proof store of that
architecture's run, and pass only the matching `--native-*` flag to `assemble`.
A Rosetta/cross-build/ARM-only result cannot replace actual AMD64 evidence.

After actual scans, inventory/license review and build provenance collection:

```sh
"$GENESIS_BIN/proof" --mode sign-assurance --assurance "$GENESIS_ASSURANCE_SUBJECT" \
  --candidate "$GENESIS_PROOF_STORE/candidate.json" --trust "$GENESIS_TRUST" \
  --signing-key "$GENESIS_ASSURANCE_SIGNER" \
  --output "$GENESIS_PROOF_STORE/assurance.json"
"$GENESIS_BIN/proof" --mode assemble \
  --candidate "$GENESIS_PROOF_STORE/candidate.json" \
  --native-amd64 "$GENESIS_PROOF_STORE/native-amd64.json" \
  --native-arm64 "$GENESIS_PROOF_STORE/native-arm64.json" \
  --assurance "$GENESIS_PROOF_STORE/assurance.json" --trust "$GENESIS_TRUST" \
  --guard "$GENESIS_GUARD" --output "$GENESIS_PROOF_STORE/bundle.json"
"$GENESIS_BIN/proof" --mode verify --candidate "$GENESIS_PROOF_STORE/bundle.json" \
  --trust "$GENESIS_TRUST" --guard "$GENESIS_GUARD" \
  --expected-source "$GENESIS_SOURCE" --expected-version "$GENESIS_VERSION" \
  --expected-build-date "$GENESIS_BUILD_DATE"
```

An invalid bundle is retained, never silently replaced; use a new destination
when correcting preparation. These commands do not execute scanners, build a
candidate, certify a campaign, upload or publish anything.

## Full rehearsal, real campaign and independent reading

The ownership probe permits an omitted `reconcile_error_code` while the
application is still reconciling. It passes only after the actual
`ownership_conflict` and a separate unchanged foreign-service inspection.
Registry recovery follows terminal failure → verified registry restoration →
original-key/original-ETag replay with unchanged terminal record, intent,
history count and signed runtime snapshots → a distinct command using the
current ETag/new key → successful C convergence. The old failed deployment is
never required or permitted to resurrect. Its runtime snapshot is a bounded,
read-only registry-fixture oracle, not a successful-convergence declaration.

Full runs allow at most four independently in-flight authenticated reads;
mutation, probe, resource and scenario lanes remain single-writer. Read slots
retain their original timestamps and request deadlines; saturation and late
slots remain explicit gaps. Baseline polling excludes only the application's
mutation lane and releases the shared application lock between probes, keeping
ordinary reads observable without resetting acknowledgement deadlines. Numeric
coverage, latency, recovery and observation-gap acceptance gates are unchanged.

An interrupted rehearsal can successfully delete its owned application/marker
fixtures yet still fail cleanup: native full-run finalization requires every
mandatory native case to be committed. Those are separate facts. Missing native
finalization or project absence is not a cleanup pass and is never suppressed.
The transcript records the UUID, the deletion and the final 404 of every project.
The reader requires them from 2026-12-18. For an earlier transcript it relies on
the controller, which also finished its cleanup only after every 404.

Only the authorized lab operator installs/enables the exact agent inside the
dedicated guest. Use persistent private paths and fixed root-owned binaries:

```sh
/opt/genesis/lab-agent --disposable-lab \
  --guard /var/lib/moduleos-genesis/guard.json \
  --key-file /var/lib/moduleos-genesis/bridge.key --listen 127.0.0.1:19091
```

Run the independent witness outside the guest using a private `WitnessConfig`
that pins the same guard, separate forwarded agent origin, agent credential,
separate witness auth/signing files, a fresh persistent state directory and
the actual mode. The controller's `--checkpoint-journal` is **this actual config
file**, not a placeholder path. Preflight reads/compares it, while the signed
running witness challenge independently verifies collector/scope/key.

```sh
"$GENESIS_BIN/witness" --config "$GENESIS_WITNESS_CONFIG" --listen 127.0.0.1:19092
"$GENESIS_BIN/controller" --mode full-rehearsal \
  --disposable-lab --single-controller \
  --lab-guard "$GENESIS_GUARD" --lab-base http://127.0.0.1:19091 \
  --bridge-key-file "$GENESIS_BRIDGE_KEY_FILE" \
  --base-url http://127.0.0.1:18080 --key-file "$GENESIS_API_KEY_FILE" \
  --target-platform linux/arm64 --expected-source "$GENESIS_SOURCE" \
  --expected-version "$GENESIS_VERSION" --expected-build-date "$GENESIS_BUILD_DATE" \
  --candidate-manifest "$GENESIS_PLATFORM_MANIFEST" --fixture-image "$GENESIS_FIXTURE_A" \
  --candidate-bundle "$GENESIS_PROOF_STORE/bundle.json" --proof-trust "$GENESIS_TRUST" \
  --witness-base http://127.0.0.1:19092 --witness-key-file "$GENESIS_WITNESS_KEY_FILE" \
  --rotation-key-file "$GENESIS_NEXT_API_KEY_FILE" \
  --checkpoint-journal "$GENESIS_WITNESS_CONFIG" --output "$GENESIS_NEW_EVIDENCE"
```

For non-mutating inventory use `--mode preflight`. Without actual inputs its
exit is 2, with exact missing gates/inputs. With provided inputs it performs
real **read-only** native/witness/canary challenges; never setup or a clock.

A fully verified fast rehearsal is eligible for the same prior-run gate as a
fully verified full rehearsal. The exact candidate, machine/profile and timing
placement must match. Prepare a fresh run, guard, agent lease,
witness journal and output. The real command changes mode to `campaign` and
adds `--rehearsal-evidence "$GENESIS_PRIOR_REHEARSAL_JSONL"` and
`--rehearsal-guard "$GENESIS_PRIOR_REHEARSAL_GUARD"`. It rereads that entire
signed record and exact proof bundle and checks the same source, candidate,
native machine/Engine/service, fixture images, SSE limits, disk/schema profile
and observation keys. Changed rubric/tools/candidate or missing rehearsal
cannot start a campaign. Named fixtures must be fresh; retain any prior
failure evidence. No automatic unsafe lab reset is implemented.

If only the signed security reports have been refreshed, preserve the original
rehearsal bundle and pass `--rehearsal-bundle`. The reader verifies that old run
against its original proof/time, then compares the entire frozen candidate
subject (including harness/tool/key identities) to the current bundle. It does
not permit a changed candidate or rubric to reuse the old rehearsal.

The CLI rereads the durable final transcript using the complete verifier before
returning success. Independently reproduce using:

```sh
go run ./deploy/swarm/genesis/cmd/evidence --guard "$GENESIS_GUARD" \
  --mode full-rehearsal --evidence "$GENESIS_NEW_EVIDENCE" \
  --candidate-bundle "$GENESIS_PROOF_STORE/bundle.json" --proof-trust "$GENESIS_TRUST"
```

Use `--mode one-hour`, `--mode fast-rehearsal` or `--mode campaign` for the
corresponding transcript. Complete outcomes are `fast_rehearsal_verified_not_qualified` or
`full_rehearsal_verified_not_qualified` with `not_qualified`, or
`one_hour_verified_not_release_approval` / `one_hour_pass` or
`campaign_verified_not_release_approval` / `campaign_pass` only after every
candidate, signature, duration, numeric, case and cleanup gate passes.
Omitting both proof arguments explicitly selects **integrity only**:
`transcript_integrity_verified_not_qualified`. It cannot certify a campaign.
The older `Verify` reader still accepts only its original partial contract and
has no pass outcome; it is not an upgrade path for old/synthetic/8C events.

### Running diagnostics and local request timing

Use `cmd/evidence --gate` with the same guard, mode and proof arguments. It
reports the complete reader's result and independently replays the numeric
rubric with both canaries enabled. The JSON includes endpoint success and
observation counts, P95 values in nanoseconds, incomplete cleanup facts and
the rejected event sequence. A growing file is read at a fixed size through its
last complete line. Exit 3 indicates incomplete evidence, exit 1 a violation,
and exit 0 a pass at the reported verification scope. During collection,
`progress.json` beside the transcript is replaced atomically at least once
per minute and at scenario boundaries. Failure and coverage checks use the
largest possible remaining denominator. The latency check uses the number of
above-threshold successes the maximum schedule could still absorb at P95.
An open scenario can still prove a fault or maintenance exclusion, so its
observations are provisional for these abort decisions.

`--on-host-lanes` requires the proof-pinned Linux agent to time the bounded
loopback API exchanges for authenticated reads, safe scale mutations and the
three public API probes. Enable the service with `--lane-api-base` or a private
`lane-api-origin` file beside the guard. The origin must be the guarded control
service's actual published loopback port. The typed agent endpoint allows only
these probes and the twelve run-owned fixture names. Scale forwards the
original application identity and generation precondition. The agent signs the
elapsed time, slot, response digest and identity. The controller checks the
response and binds the receipt into the evidence. The independent witness
continues to use its own Mac process, key, journal and reconnecting agent
forward. Through reboot the controller keeps ownership of the clock and
transcript. SSH time stays in the request deadline and availability
observations. The external direct and ingress canaries retain their loopback
forwards and availability gates.

Final release still requires current security recheck, maintainer approval,
publication of the **same** tested bytes, and anonymous exact-asset smoke
**after publication**. The harness neither publishes nor approves release.

## Trust, evidence and verification limits

Signatures prove possession of pinned keys and integrity/origin, **not physical
truth**, honest report generation, hardware attestation or an independently
published timestamp. The native collector checks actual guest executable,
kernel and Engine architecture; the operator must document the genuine native
hypervisor/host profile, not present full-system emulation as native hardware.
The external witness provides a separate local audit log, not a public TSA.
Preserve both private originals, publish only allowlisted sanitized records,
hashes and a reproducible human report, and state these limits.

There are no supplied real signed candidate reports, one-hour or 24-hour
results. Missing exact native AMD64 evidence, an unsigned/dev candidate,
unprepared bounded storage/fixtures, absent independent witness or failed
recovery must remain explicit blockers, not excuses for a partial timer.

## Local validation (no daemon needed)

```sh
env GOTOOLCHAIN=go1.26.12 go test -count=2 -timeout 3m ./deploy/swarm/genesis/...
env GOTOOLCHAIN=go1.26.12 go test -race -count=2 -timeout 5m ./deploy/swarm/genesis/...
env GOTOOLCHAIN=go1.26.12 go test -cover ./deploy/swarm/genesis/...
env GOTOOLCHAIN=go1.26.12 go vet ./deploy/swarm/genesis/...
```

Unit tests use synthetic signatures and protocol/Unix mock Engines. They never
contact a shared daemon, reboot a guest, run fault injections or manufacture a
physical qualification claim. In particular, a synthetic signed integrity model
cannot pass the complete candidate/semantic reader. A full real native
end-to-end run and exact frozen inputs remain mandatory.
