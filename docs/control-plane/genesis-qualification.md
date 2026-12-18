# Genesis one-hour qualification report

Result: the v0.1.0 candidate **passed** the [one-hour gate](https://github.com/mevlutkural/moduleos/issues/65)
on linux/arm64 and on linux/amd64. This is not release approval. Genesis has not
been released, and the steps in [What remains](#what-remains) are still open.

The runs support no claim about 24-hour endurance, uptime, capacity, high
availability or other hosts. No 24-hour run has passed.

## Candidate

Both architectures ran the same source revision, built once and used by digest.

| Item | Value |
| --- | --- |
| Version | `v0.1.0` |
| Source revision | `9eb8b9fa6d7e7c6eecc25b312281abef109f4300` |
| OCI index | `sha256:b5df11c5c5171d604166017a75b1a08158ee79628fdcde7997dedf1bd486d94e` |
| linux/arm64 manifest | `sha256:bc5f793c07699ee97fa41f4c4ff933abc99710a83693940e332529c42b287626` |
| linux/amd64 manifest | `sha256:64d0eff2d5c2e764458c79e528062f1d82e5b8f5ddfba8e35ac2839821dce510` |
| Harness source archive | `sha256:79b7780f2845fa1a69f367b7713fe22fa759d5631682964ad4537b36e18fd351` |

The harness in [`deploy/swarm/genesis`](../../deploy/swarm/genesis/README.md) and
the two relay files it uses from `deploy/swarm/operations` come from that
archive. The code in this repository is newer: code review after the runs found
defects in the harness, and they were fixed. The product was not changed.

- Most fixes concern what happens after an interrupted run: recovery deletes only
  resources with a recorded create response, refuses new faults from an old
  controller, and removes what an aborted fault left behind.
- Some fixes also change steps of a normal run. The run records the UUID of every
  resource it creates, and a project intent only after checking that the name is
  free. The restore copy and the rotated Secret carry the lease of their fault.
  The next start time comes from the exact event that ended a scenario. The lease
  timer repeats a failed reversal.
- The disk-full scenario compared only the identity and generation of the last
  acknowledged application state. It now also proves the content, including the
  environment values that the API redacts. In both passing runs the first write
  under full disk was rejected, so the created state was the last acknowledged one.
  The signed service specification and the container were the same before and after.
- Every transcript line now carries a MAC under the private lab key, and recovery
  accepts only such a transcript. The stored transcripts predate this.
- The govulncheck report in both stored assurances was collected on macOS, so it did
  not cover Linux-only code. On 2026-12-17 the same source (`9eb8b9f`) was scanned for
  linux/amd64 and linux/arm64 with the build settings of the image: no
  vulnerabilities found. An assurance from 2026-12-18 on must hold both scans.

- The transcript now records the deletion and the final 404 of every project. The
  stored transcripts do not: for both passing runs, project removal rests on the
  controller, which finished its cleanup only after every 404.
- An out-of-memory kill of a control-plane task that was already being replaced is
  now a failure too. The passing runs checked only the current task at each sample.

Neither passing run was interrupted or needed recovery. The fixed verifier was run
again on the stored evidence of both, and both still pass. It excludes slightly less
time around faults, so it counts more responses: 16,518 instead of 16,437 on arm64
and 17,089 instead of 17,084 on amd64, all successful. Every other result is
identical, and the tables below show the original numbers. No one-hour run has been
made with the fixed harness.

## Attempts

Every one-hour attempt is listed. Times are UTC.

| Attempt | Run ID | Started | Outcome |
| --- | --- | --- | --- |
| arm64, first | `genesis-fb6c80da2cbc8913` | 2026-12-16 03:16 | Did not pass. Proposed as INVALID (test host) |
| arm64, second | `genesis-5f5cf6f5ff07399d` | 2026-12-16 19:05 | PASS |
| amd64, first | `genesis-0803aed40a38c7cd` | 2026-12-17 13:59 | PASS |

Shorter rehearsals came before these attempts. They do not count towards the
gate. They exposed product defects, including [#69](https://github.com/mevlutkural/moduleos/pull/69) and
[#72](https://github.com/mevlutkural/moduleos/pull/72), which were fixed before this candidate was built.

### The first arm64 attempt

The run stopped after 1,766 seconds in the Docker connection loss scenario. Two
reads timed out, a scheduled observation was missed, and a target observation
could not be collected. The controller's own cleanup also failed. The harness
recovery command later removed everything the run had created.

The evidence points to the computer hosting the virtual machine:

- The virtual machine logged nothing for about five seconds at the moment of the
  failure. ModuleOS, Docker and the kernel all went silent together, while the
  host computer kept logging.
- The host had run out of memory. It created new swap files about two minutes and
  about one minute before the pause, and an unrelated build was running on it.

The memory shortage and the pause are recorded. That one caused the other is
very likely but was not measured directly. Classifying the attempt as INVALID
is therefore a proposal for the maintainer, not a settled result. The candidate
and the thresholds were not changed for the second attempt. A check of the
host's memory and load was added before launch.

## Environment

| | linux/arm64 | linux/amd64 |
| --- | --- | --- |
| Target | Local virtual machine | Rented cloud server |
| OS and kernel | Ubuntu 24.04.5 LTS, 6.8.0-155 | Ubuntu 24.04.5 LTS, 6.8.0-155 |
| Docker | 29.2.1, rootful, single Swarm manager | 29.2.1, rootful, single Swarm manager |
| CPU and memory | 4 CPUs, 8 GB | 4 CPUs, 8 GB |
| Disk | 82 GB | 161 GB |
| Controller, witness and evidence | On the computer hosting the VM | On the target, as systemd services |

Both targets were dedicated to the test and held no production data.

## Results

| Criterion | Limit | arm64 | amd64 |
| --- | ---: | ---: | ---: |
| Measured time | at least 3,600 s | 3,600 s | 3,600 s |
| Scenarios completed | all required | 17 of 17 | 16 of 16 |
| Scheduled observations recorded | at least 99.5% | 17,663 of 17,663 | 18,135 of 18,135 |
| Expected responses outside fault windows | at least 99.9% per endpoint | 16,437 of 16,437 | 17,084 of 17,084 |
| Authenticated read p95 | 250 ms | 7.3 ms | 3.7 ms |
| Mutation acceptance p95 | 750 ms | 20.8 ms | 11.2 ms |
| Memory (RSS) p95, early to late | growth up to 32 MiB | 21.5 to 21.0 MiB | 22.0 to 21.7 MiB |
| File descriptors p95, early to late | growth up to 8 | 17 to 17 | 17 to 17 |
| Cleanup | complete | pass | pass |
| Offline evidence verification | pass | pass | pass |

Responses were missing only inside the windows of the injected faults: 163
samples on arm64 and 110 on amd64. Those are excluded from the response row, as
the gate defines. The latency figures describe these two hosts under this light
load. They are not a comparison of the architectures or a performance claim.

### Scenarios and recovery

Recovery is the time from removing the fault until the harness had verified the
service again. For the reboot it starts at the reboot command.

| Scenario | Recovery limit | arm64 | amd64 |
| --- | ---: | ---: | ---: |
| Application data on a bind mount | – | pass | pass |
| Early baseline | – | pass | pass |
| Concurrent and conflicting mutations, rollout, rollback, recreation | – | pass | pass |
| Log stream limits, cancellation and reuse | – | pass | pass |
| Docker connection loss | 120 s | 55.5 s | 21.4 s |
| Docker Engine restart | 180 s | 25.6 s | 28.6 s |
| Registry outage | 300 s | 31.5 s | 25.0 s |
| Observer path loss | 120 s | 0.1 s | under 0.1 s |
| Ingress loss | 180 s | 0.1 s | 0.1 s |
| Accepted response lost, then replayed | 300 s | 35.8 s | 43.3 s |
| Control-plane crash | 120 s | 28.1 s | 27.7 s |
| Graceful shutdown with active streams | 120 s | 28.6 s | 28.3 s |
| Disk full (`ENOSPC`) | 180 s | 1.3 s | 2.0 s |
| Offline backup and restore | 300 s | 13.7 s | 15.2 s |
| API key rotation | 300 s | 14.1 s | 14.8 s |
| Target reboot | 300 s | 56.0 s | **not run** |
| Late baseline | – | pass | pass |

The amd64 run omits the target reboot because its controller runs on the target.
Reboot recovery is therefore verified on arm64 only.

## Evidence

The raw evidence is kept privately and is not part of this repository. These
digests identify the files behind this report.

| File | SHA-256 |
| --- | --- |
| arm64, first: `evidence.jsonl` | `f3f26188888d5820bcaa8b3e095e964cb76b22876bc3945bb1a59f9e3597e67f` |
| arm64, first: `result.json` | `6135551af47eed51868be7af902221d7f97944b68f6afa2ac50d3f734acab779` |
| arm64, second: `evidence.jsonl` | `565a230b37fd96f9f729edfaa1d7508b3d545a6b546e70517277311b54520789` |
| arm64, second: `result.json` | `91e4c100856e75016f5f781e491e7f8538eb4cafbe7908e52bd0cb6f20ba80a2` |
| arm64, second: `verification.json` | `48051838a65c8810fd064e88b2da6467fb930c96deae3609d90252b671d40382` |
| amd64, first: `evidence.jsonl` | `4bc366e8b451faff73df7b756c64bc903a01896b7ccacef6294bfa3e30a997ae` |
| amd64, first: `result.json` | `b6dc02e977e67f9e7d98735f0f40863cc65a2e08fa95532b7b336c065d5c547c` |
| amd64, first: `verification.json` | `7ba1652b6f4c797ee0d458f87ebfd6c516ce703c4b3389631be716ee2d2aeb83` |

## What remains

- The maintainer decides how the first arm64 attempt is classified.
- Vulnerability and secret scans are repeated shortly before release. The scans
  of 2026-12-17 found no secrets, no vulnerable code reachable from the source,
  and no HIGH or CRITICAL image vulnerabilities.
- Sanitized evidence, SBOMs, notices, checksums, signatures and provenance are
  prepared as release assets.
- The maintainer approves the release.
- After publication, an anonymous pull confirms that the published digests are
  the ones tested here.
