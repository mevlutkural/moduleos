# Control-plane migration audit

Audit date: 2026-11-29. Audited source:
[`383d8c9dbd447ca3b312383f97c30b0a0b814819`](https://github.com/mevlutkural/moduleos/tree/383d8c9dbd447ca3b312383f97c30b0a0b814819).

Status: Independent verification passed.
This report is not release authorization. It records the final migration audit
for [the control-plane migration](https://github.com/mevlutkural/moduleos/issues/1),
not a claim that Genesis has been published or passed its 24-hour release gate.

> **Note, 2026-12-16:** the release gate was changed after this audit. A
> [one-hour qualification](https://github.com/mevlutkural/moduleos/issues/65) on
> linux/arm64 and then linux/amd64 replaces the 24-hour campaign. The text below
> is the historical record and still names the gate that applied at the audit.
> No 24-hour run has passed.

## Scope and decision boundary

The audit asks whether the public repository is self-contained and is the
source of truth for the **implemented Genesis control plane**. It covers source
boundaries, dependency resolution, builds, tests, public contracts,
documentation, operational evidence, security observations and migration trace.
It does not certify behavioral parity with every historical private prototype,
future roadmap feature or deployment environment.

The implemented boundary remains one control-plane replica on a dedicated
rootful Linux single-node Swarm manager, local Docker Unix socket, local SQLite
WAL volume, image-based workloads and a versioned HTTP API. Workload replicas
are not control-plane HA. External Traefik, TLS, DNS and host supervision remain
external responsibilities. Dashboard, product CLI, installer/uninstaller,
source builder, registry, federation and multi-node placement are not migration
deliverables. See [architecture](architecture.md) and [repository boundaries](../REPOSITORY_STRUCTURE.md).

## Source inventory and independence

The pinned public tree was inspected, and a separate full HTTPS clone was used
for independent verification. No local reference clone, copied private source
tree, module replacement or pre-existing project cache was needed to resolve
the public source and its dependencies.

| Boundary | Audited public location | Finding |
|---|---|---|
| Go dependency/release boundary | Root `go.mod` and `go.sum` | One root module; no additional modules, workspace file, local `replace` directive or vendored private source. |
| Backend and executable composition | `apps/control-plane/` | Sole production Go backend; thin `cmd/moduleosd` entrypoint, bootstrap composition, separate API and daemon lifecycle responsibilities. The container entrypoint belongs to the same application. |
| Persistence and convergence | `apps/control-plane/internal/` | Store/migrations, application services, Swarm adapter, reconciler and watcher remain application-owned. |
| Public HTTP contract | `packages/api-contract/` | Canonical OpenAPI and parity/validation tests, not a second backend. |
| Deployment and qualification | `deploy/swarm/`, `scripts/`, `.github/` | Official deploy assets, test fixtures and CI helpers; Go qualification tools outside the application are not a second product daemon or implemented operator CLI. |
| Architecture and operations | `docs/control-plane/`, `docs/adr/`, application/deployment READMEs | Current public configuration, runbook, architecture and accepted decisions. Future directories in the structure guide are explicitly a target layout, not implemented capabilities. |

The base contains 253 tracked files, including 141 Go files under
`apps/control-plane/`. Inventory checks found no tracked Git links/submodules, symlinks, ignored files,
local databases, environment credential files, generated executable output or
private planning notes. No source/build/test/runtime/documentation path
dependency on the private development workspace was found in the audited tree.
Secret scans are recorded separately below; a filename inventory alone cannot
prove absence of sensitive data.

## Acceptance evidence

The [post-merge CI run](https://github.com/mevlutkural/moduleos/actions/runs/46066242443)
ran on the exact audited SHA on 2026-11-27 and completed **12 of 12 jobs
successfully**. The following are different evidence boundaries, not
interchangeable forms of a single generic test pass:

| Evidence | Result and boundary |
|---|---|
| [Source quality](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129745) | Passed formatting, workflow validation, dependency integrity, static analysis, builds, process qualification, unit/regression tests and OpenAPI checks. |
| [Coverage](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129652) and [Race](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129366) | Passed per-package architectural coverage floors and race-enabled tests. Coverage is not a proof that every edge case exists. |
| [Integration](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129738) | Passed real Docker/Swarm in-process qualification on native Linux amd64. This is not merely a mocked Engine test. |
| [Stack smoke](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129599) | Passed the official deployment contract on a disposable native Linux amd64 manager. |
| [Operational qualification](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129646) | Passed the short black-box amd64 journey and cleanup, including real workload lifecycle/deployments, logs, restart/drift repair, ownership conflict, scoped Unix-connection outage/recovery, external Traefik, offline restore and deletion. It is not a 24-hour campaign. |
| [Native amd64 image](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129754) and [native arm64 image](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129654) | Each passed production-container execution and a scan of that same image. Native arm64 container smoke is not full arm64 Swarm operational qualification. Cross-compilation alone is not runtime evidence. |
| [Deploy assets](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129679) | Passed shell/Dockerfile lint and complete stack-render validation. |
| [Vulnerability](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129582) and [Secrets](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140732129722) | Passed the configured reachable-Go-vulnerability and full-history secret gates at that run's database state. This does not mean no advisory exists anywhere in the dependency graph. |
| [Quality aggregate](https://github.com/mevlutkural/moduleos/actions/runs/46066242443/job/140736957007) | Passed after all required runtime dependencies succeeded. The workflow uses `always()` and fails closed on failed, cancelled or skipped dependent qualification jobs. |

The [same-SHA scheduled Security run](https://github.com/mevlutkural/moduleos/actions/runs/46266852032)
also passed on 2026-11-29. Its scope is reachable Go vulnerability scanning;
it does not rerun every container or operational gate.

### Preserved behavior and non-happy-path evidence

The public architecture and tests preserve these migration invariants:

- Desired state is durable and separate from observations; reconciliation is
  the sole deterministic, idempotent, ownership-scoped runtime mutation
  authority. Watcher feedback enqueues work; startup/periodic scans repair gaps.
- Application mutations bind UUID and generation, reject stale incarnations,
  and preserve no-op behavior. Durable deploy command replay is distinct from
  retrying a new deployment; rollback uses an eligible immutable image, not a
  database or app-data downgrade.
- Runtime ownership conflicts fail closed; foreign resources and canaries are
  preserved. Deletion uses finalization rather than name-based pruning.
- Config validation precedes startup; file-backed production credentials are
  required. Docker loss yields live/not-ready behavior rather than an automatic
  fatal startup condition. Critical worker failure and orderly shutdown have
  separate lifecycle outcomes and bounded cleanup.
- Tests cover malformed input, limits, stale generation/incarnation, replay,
  concurrency/races, cancellation, migration failures, restart/crash windows,
  recovery, unsafe mounts, secret sources and operational cleanup failures.

These are concrete tested boundaries, not a guarantee against all failures.
See [the architecture and ADR index](architecture.md),
[configuration](configuration.md), [operational cases](../../deploy/swarm/operations/README.md)
and [CI entry points](../../scripts/README.md) for their contracts and limits.

### Runbook rehearsal is separate evidence

The maintainer's [Phase 8D rehearsal record](https://github.com/mevlutkural/moduleos/issues/42#issuecomment-7257689937)
reports the published procedures exercised from the audited merge on an
isolated **OrbStack Ubuntu 24.04 ARM64 guest**, rootful Docker Engine 29.1.3,
one Swarm manager. It records install/preflight/deploy, authenticated smoke,
same-image/same-volume single-key rotation (new key 200, old key 401), offline
backup/restore into a separate volume, manifest/integrity/FK/schema checks,
preserved application identity/history and subsequent convergence, and shutdown
with external objects/workload preserved.

That guest used Docker's **VFS** driver because the nested default overlay
snapshotter could not mount during build. This is bounded, maintainer-reported
Linux ARM64 VM evidence, not a hosted native-amd64 CI substitute, a full native
arm64 operational-suite pass, a general overlay-storage compatibility claim or
the Genesis 24-hour gate. Raw private logs, snapshots and credentials are not
published in this report.

## Independent clean-clone verification

A separate public HTTPS clone was pinned to the full audited SHA. Verification
used Go 1.26.11 on Darwin/arm64, `GOENV=off`, `GOWORK=off` and newly isolated
module/build caches. No local Go workspace or developer module replacement was
allowed to supply missing code. Linux runtime evidence comes from the same-SHA
CI above, not from claiming the Mac reproduced those jobs.

All independent checks below completed with exit status 0. Documentation/source
inventory checks completed on the audited base: **23 Markdown files, 94
relative links and 23 shell blocks** passed the checked link/syntax rules.
Those counts describe the base before adding this audit report, not a claim of
exhaustive execution of every documented procedure.

| Independent check | Result and scope |
|---|---|
| Public clone and dependency resolution | PASS: non-shallow HTTPS clone; pinned SHA; isolated module/build caches; public dependency download, `go mod verify` and `go mod tidy -diff`. |
| Toolchain and native daemon | PASS: Go 1.26.11 Darwin/arm64; native `go build -trimpath` daemon with CGO enabled; embedded build/module metadata checked. This is a build identity check, not Linux runtime qualification. |
| Formatting, build and static analysis | PASS: formatting, `go build ./...`, `go vet ./...`; no source-tree changes produced. |
| Static Linux builds | PASS: both `moduleosd` and `moduleosd-container`, each for Linux/amd64 and Linux/arm64 with `CGO_ENABLED=0`. Four build targets, not four native execution tests. |
| Full and race suites | PASS: separate `go test -count=1 -timeout=8m ./...` and `go test -race -count=1 -timeout=8m ./...`. Tagged real Swarm/container journeys were not executed on the Mac. |
| Coverage | PASS: all 16 existing per-package architectural floors, unchanged. |
| API contract | PASS: OpenAPI validation score 100/100 and public router/contract tests in the full suite. |
| Reachability and secrets | PASS: `govulncheck` 1.1.4, plus redacted Gitleaks 8.30.1 on full Git history (32 scanned commits) and current file tree. The module-only advisory below remains visible. |
| End state | PASS: the independent pinned source tree remained clean after verification. This report is authored separately; no hidden source correction was applied to obtain a pass. |

Local coverage percentages were: API 96.4, response helpers 97.0, handlers 90.1,
middleware 98.1, application services 90.8, reconciler 88.6, store 84.7,
Swarm adapter 90.6, watcher 94.1, configuration 96.2, build information/banner/
logger 100, bootstrap 95.9, daemon lifecycle 99.1 and container entrypoint 98.9.
These are results of this run, not replacements for the checked-in floors or
proof of comprehensive behavioral coverage.

## Security observations and dependency candidates

Security observations are a dated snapshot, not an exemption from future scans:

- The independent `govulncheck` run reports **0 reachable vulnerabilities and
  0 vulnerabilities in imported packages**, but **one module-level advisory**:
  [GO-2026-5932](https://pkg.go.dev/vuln/GO-2026-5932) for the unused OpenPGP
  packages in required `golang.org/x/crypto@v0.58.0`. The affected packages were
  not imported in that scan. Separate `GOOS=linux CGO_ENABLED=0` dependency lists
  for **both production commands on amd64 and arm64** also contained no
  `golang.org/x/crypto/openpgp` package or any of its `/`-prefixed subpackages;
  `go mod why` reported no need for the OpenPGP package. This is not evidence of reachable exploitation,
  nor permission to add OpenPGP use or suppress the advisory. Dependency updates
  and fresh reachability/image scans remain required as scope changes.
- The GitHub Dependabot alerts API returned HTTP 403 explicitly stating that
  alerts are disabled for the repository. No alert inventory was available.
  Dependabot version-update PRs and CI security scans do not prove that service
  is enabled or that no other advisory exists. No repository setting was changed.
- Open dependency candidates [#36](https://github.com/mevlutkural/moduleos/pull/36),
  [#59](https://github.com/mevlutkural/moduleos/pull/59),
  [#61](https://github.com/mevlutkural/moduleos/pull/61) and
  [#62](https://github.com/mevlutkural/moduleos/pull/62) are separate proposed
  changes, not the audited main tree. Their qualification must be evaluated on
  their own heads; no bot PR was merged or changed by this audit.
- In particular, #61 proposes Go 1.27.3 in the build image. The
  [official Go release history](https://go.dev/doc/devel/release) lists later
  security fixes in 1.27.4 and corresponding supported-line fixes in 1.26.11.
  Main's 1.26.11 is the patched supported-line baseline at the audit date;
  a higher minor version alone is not a safer upgrade. #61's earlier green
  checks do not qualify an outdated patch level for a new release.
- #62 has failed Source quality, Race and aggregate Quality checks. This is a
  candidate-branch issue, not a failure of the audited main CI. It must not
  bypass required checks; this report does not diagnose or fix that PR.

The local scan's platform, advisory database time and reachability analysis
limit its conclusions. Same-SHA Linux CI and both native image scans provide
additional, different evidence; none is a permanent no-vulnerability warranty.

## Migration history and review trace

The audited main history contains 32 commits: **31 post-foundation commits
map to merged GitHub PRs/squash results**. The original
[`2e9a045`](https://github.com/mevlutkural/moduleos/commit/2e9a045)
is the original open-source scaffold rather than a migrated backend layer;
it is explicitly excluded from the 31 mapped PR-delivered increments.
Phase 8D's [#63](https://github.com/mevlutkural/moduleos/pull/63) maps to the
audited `383d8c9` merge. The migration tracker records the earlier layer-by-layer
deliveries and intentional corrections.

PR/commit mapping demonstrates public provenance and incremental integration;
it **does not prove the timing of every private pre-commit review**. Public
review records and maintainer confirmations are separate evidence. This audit
neither invents missing review history nor concludes that a review was skipped
merely because its private timing cannot be reconstructed from Git.

## Reproducing the public-source checks

Start with Git, a supported Go launcher, native C toolchain for the race
detector, Bash and network access to public module/tool databases. Use a fresh
directory and full HTTPS clone; do not copy a developer checkout or run the
destructive integration/operational runners on a shared Docker host.

```bash
set -euo pipefail
audit_dir=$(mktemp -d)
GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
  git clone https://github.com/mevlutkural/moduleos.git "$audit_dir/repo"
cd "$audit_dir/repo"
git switch --detach 383d8c9dbd447ca3b312383f97c30b0a0b814819
test "$(git rev-parse HEAD)" = 383d8c9dbd447ca3b312383f97c30b0a0b814819
source_status=$(git status --porcelain)
test -z "$source_status"
unset GOFLAGS GOOS GOARCH GOPRIVATE GONOPROXY GONOSUMDB
export GOENV=off GOWORK=off GOTOOLCHAIN=go1.26.11 CGO_ENABLED=1
export GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org
export GOPATH="$audit_dir/gopath" GOMODCACHE="$audit_dir/modules" GOCACHE="$audit_dir/build-cache"
mkdir -p "$GOPATH" "$GOMODCACHE" "$GOCACHE"
go version
test "$(go env GOVERSION)" = go1.26.11
unformatted=$(gofmt -l .)
test -z "$unformatted"
go mod download
go mod verify
go mod tidy -diff
go build ./...
go build -trimpath -o "$audit_dir/moduleosd" ./apps/control-plane/cmd/moduleosd
go version -m "$audit_dir/moduleosd"
./scripts/check-moduleosd-build.sh
go vet ./...
go test -count=1 -timeout=8m ./...
go test -race -count=1 -timeout=8m ./...
./scripts/check-coverage.sh
./scripts/check-openapi.sh
go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 -show verbose ./...
go mod why golang.org/x/crypto/openpgp
for architecture in amd64 arm64; do
  dependencies=$(GOOS=linux GOARCH="$architecture" CGO_ENABLED=0 go list -deps \
    ./apps/control-plane/cmd/moduleosd ./apps/control-plane/cmd/moduleosd-container)
  if grep -Eq '^golang.org/x/crypto/openpgp(/|$)' <<< "$dependencies"; then
    printf 'Unexpected OpenPGP production dependency\n' >&2
    exit 1
  fi
done
go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --redact --no-banner .
go run github.com/zricethezav/gitleaks/v8@v8.30.1 dir --redact --no-banner .
source_status=$(git status --porcelain)
test -z "$source_status"
```

This recipe is a reproducible local subset, not a replacement for the complete
[CI workflow](../../.github/workflows/ci.yml). Use its exact pinned linter and
image-scanner installation scripts on the documented native Linux runners.
Real Swarm suites require separate fresh disposable environments and explicit
guards; see [script guidance](../../scripts/README.md). Retain commands, exit
statuses, toolchain/platform and sanitized outcomes privately for an audit run;
do not upload raw credentials, SQLite state, host paths or unrestricted logs.
New vulnerability database results may legitimately differ from this snapshot.

## Completion and remaining release work

No migration-blocking defect was found within the audited public scope by the
independent source checks, clean-clone verification and same-SHA public CI.
Technical evidence supports maintainer acceptance of the public repository as
the implemented control-plane source of truth. Historical private review
timing remains a stated evidence limitation, not a newly proven fact.

Final migration acceptance is recorded through maintainer review and merge of
the audit PR. This report changes documentation only; it does not itself change
product behavior, workflows, repository settings, dependencies, issue state or
published artifacts.

Even after migration acceptance, Genesis **must not be published** until the
separate immutable-candidate release qualification has passed, including the
mandatory evidence-producing **24-hour Linux campaign** and the remaining
release-integrity requirements. Short operational CI, the ARM64 runbook
rehearsal and clean-clone success do not satisfy that gate. Migration acceptance
is not artifact signing, SBOM/provenance generation, packaging or release approval.
