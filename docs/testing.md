# Testing

Automated testing is a first-class part of the project: tests are written with the code,
the core suite needs **no credentials and no network**, and what the suite cannot prove is
stated explicitly below.

## The layers

| Layer | Where | What it proves |
|---|---|---|
| Unit, table-driven | next to each package | resource maths, reservations, scheduler placement, config validation, state machine, retry/backoff, redaction, enrollment tokens, cleanup decisions |
| Concurrency | `internal/resources`, `internal/controller`, `internal/storage`, `internal/rpc` | no double allocation under 200 racing reservations; simultaneous scale-up; competing pools on one node; duplicate events; single-use enrollment tokens under race; run with `-race` |
| Fuzz | `FuzzParseBytes`, `FuzzParseCPU`, `FuzzParse` (config), `FuzzParseGitHubURL`, `FuzzTransitions`, `FuzzDesired`, `FuzzSafeJoin`, `FuzzLedgerInvariant` | parsers never panic; reservations never exceed capacity; invalid transitions are rejected; archive paths never escape |
| Process | `internal/executor/native`, `internal/agent` | real process start/stop using a **fake runner binary** (`internal/testutil/fakerunner`): success, non-zero exit, hang, ignoring SIGTERM, child processes, output markers, cleanup failure and retry |
| Controller integration | `internal/controller` | the real controller + scheduler + agent against a narrow fake GitHub interface: scale-up/down, scale-to-zero, backoff, restart, drain, node loss, orphan and lost-runner reconciliation |
| End-to-end vs fake GitHub | `test/e2e`, `test/fakegithub` | the real controller, agent, native executor **and the official scale set SDK** against an in-memory fake of the scale set HTTP service: three concurrent jobs on one host, queueing at capacity, 503s and expired session tokens, controller restart without duplicates |
| Installer scripts | `scripts/test-install.sh`, `scripts/test-install.ps1` | download, checksum verification (fail closed), dry run, upgrade backup, refusal to clobber, pass-through, input validation - against a local fake release |
| Distributed, one machine | `test/distributed` | controller + several agents over real mutual-TLS gRPC: enrollment, certificate validation, heartbeats, reconnect, restarts, draining, reconciliation |
| Real GitHub (opt-in) | `test/realgithub` | the end-to-end behaviour on real GitHub: see below |

### Running the core suite locally

```sh
go test ./...                    # everything, no credentials
go test -race ./...              # with the race detector
go test -race ./test/e2e/...     # the end-to-end suite against the fake service
./scripts/coverage.sh            # tests + coverage thresholds
./scripts/test-install.sh        # installer tests (needs python3)
```

Tests never touch real GitHub, never need administrator rights unless explicitly tagged or
skipped (`TestRealPrivilegeDrop` skips unless run as root), and never perform destructive host
operations: they work in temporary directories.

### Coverage targets (enforced by `scripts/coverage.sh` in CI)

| Area | Threshold |
|---|---|
| `internal/scheduler` | ≥ 90 % |
| `internal/resources` (reservation logic) | ≥ 90 % |
| `internal/runner/state.go` (lifecycle state machine) | ≥ 90 % |
| `internal/config` | ≥ 90 % |
| `internal/controller` | ≥ 85 % |
| Overall business logic | ≥ 85 % |

Overall excludes `cmd/`, wiring (`internal/app`), test helpers (`test/`, `internal/testutil`),
OS wrappers (`internal/platform`, `internal/service`; assessed by the platform CI jobs),
generated protobuf code and OS-suffixed files. Coverage is meant to measure behaviour (error
paths, recovery, concurrency), not constructors; do not add tests that only inflate it.

Measured values for the current tree are in the release notes / PR output of
`scripts/coverage.sh`; run it yourself to see them.

## What has actually been validated, and where

Be precise about evidence. Cross-compilation proves a platform **builds**, not that it
**works**.

| Claim | Evidence |
|---|---|
| Logic, scheduling, state machine, controller, agent | automated tests on the development machine (macOS arm64) and Linux CI |
| Runs on Linux amd64 / arm64 | CI `platform.yml` native jobs (unit/integration with fake runner) once the repository's CI has run |
| Runs on macOS arm64 | development machine + CI `platform.yml` (scheduled/release) |
| Runs on Windows amd64 | CI `platform.yml` native job only (Job Object and process tree code runs there); **no hands-on validation** |
| Windows arm64, macOS amd64, Linux arm64 on real hardware | **compiled only**; not runtime-validated |
| Official `actions/runner` actually executing a job under Baremetal | **not validated in automated tests**: the runner is replaced by a fake binary. Needs the real-GitHub procedure |
| Behaviour against the real scale set service | **not validated**: see "Assumptions to verify" |
| Container executor | verified against a real Docker daemon with a scripted image of the official layout; **not** against the real official runner image |
| `user` executor privilege drop | `TestRealPrivilegeDrop` requires root; **not run** in development |
| Distributed mode on one machine | automated tests (`test/distributed`): real mutual-TLS gRPC between a controller and several agents in one test process |
| Distributed mode on two physical machines / a real network | **unverified** |
| Installers on the intended OSes | `install.sh` tested on macOS (bash and dash) against a local fake release; Linux via CI; `install.ps1` smoke test runs on Windows CI only |

### Assumptions to verify against real GitHub

The fake GitHub service encodes assumptions that the real-GitHub run must confirm:

1. **`TotalAssignedJobs` around `JobAvailable`.** The controller scales on
   `statistics.TotalAssignedJobs`, as the SDK guidance says. The fake counts a job as assigned
   from the moment it is announced in a `JobAvailable` message (before acquisition). If the real
   service only counts it after `AcquireJobs`, demand would be seen one message later; verify
   that a freshly queued job leads to a runner without delay.
2. **Runner log markers.** The agent infers *ready* and *running* from the runner's output lines
   `Listening for Jobs` and `Running job:` (verified against the runner's source), with a
   20-second liveness fallback if they are not seen. Verify with a real runner that
   `baremetal status` shows idle then running.
3. **`Runner.Listener run` with `ACTIONS_RUNNER_INPUT_JITCONFIG`.** Verified in the runner source
   (`CommandSettings`), exercised for real only in the procedure below.
4. **PAT / App permissions** documented in [github-authentication.md](github-authentication.md).

## Real GitHub end-to-end (opt-in, never automatic)

> **Use a dedicated PRIVATE test repository.** The suite pushes workflow files to the default
> branch, dispatches workflows, creates and deletes runner scale sets, and runs real jobs on
> the machine it runs on **with the native executor**. Never point it at a production or public
> repository. The harness refuses public repositories unless
> `BAREMETAL_E2E_ALLOW_PUBLIC=I-UNDERSTAND-THE-RISK` is set (don't).

### Setup

1. Create a new private repository (e.g. `YOU/baremetal-e2e`) with at least one commit so it has a
   default branch. Keep its Actions enabled.
2. Create a token for **that repository only** (fine-grained PAT):
   Administration: read and write (runner registration, list runners), Contents: read and write
   (push the workflow files), Actions: read and write (dispatch, read runs), and **Workflows: read
   and write** (writing `.github/workflows/*`). For a classic token: `repo` + `workflow`.
3. The machine needs free resources for three small runners (each reserves 1 CPU, 1 GiB, 2 GiB
   disk on top of the node reserve), network access to GitHub, and the runner's OS dependencies
   (`baremetal doctor`).
4. Run:

```sh
export BAREMETAL_E2E_REPO=YOU/baremetal-e2e
export BAREMETAL_E2E_TOKEN=github_pat_...                 # never commit or log it
# optional: use a prebuilt binary instead of building from source
# export BAREMETAL_E2E_BINARY=/path/to/baremetal
go test -tags realgithub -count=1 -timeout 60m -v ./test/realgithub/...
```

Without those variables the tests **skip**; without the build tag they are not even compiled.
Each test starts its own standalone `baremetal run` with a unique pool name (`bm-e2e-*`), and
deletes its workflow files and scale set when done.

### The ten scenarios

| # | Scenario | How |
|---|---|---|
| 1 | One GitHub workflow executes successfully | **automated**: `TestReal01And07_...` |
| 2 | Three independent jobs run concurrently on a capable node | **automated**: `TestReal02To04_...` (jobs' start/end times must overlap) |
| 3 | GitHub runners are ephemeral | **automated**: three distinct runners, none reused by a second run |
| 4 | Jobs complete and runner registrations disappear | **automated**: `GET /actions/runners` shows none with the `baremetal-` prefix |
| 5 | A failed job does not prevent subsequent jobs | **automated**: `TestReal05_...` |
| 6 | An interrupted runner is cleaned up | **manual**, below |
| 7 | Scale-to-zero works | **automated**: asserted after scenarios 1, 2-4 and 5 |
| 8 | A second physical machine can join and receive work | **manual**, below |
| 9 | A controller restart does not create duplicate runners | **manual**, below |
| 10 | Jobs remain queued safely when no resources are available | **automated**: `TestReal10_...` (a reservation no node can satisfy; the run stays queued and no runner starts) |

#### Scenario 6 (manual): interrupted runner

1. `baremetal init --github https://github.com/YOU/baremetal-e2e --pool-name bm-manual --no-service`, then
   `baremetal run` in one terminal.
2. Push a workflow with `runs-on: bm-manual` and a step `sleep 300`; dispatch it.
3. When `baremetal runners list` shows the runner `running`, kill the **runner** process hard
   (`pkill -9 -f Runner.Listener` on Linux/macOS; Task Manager on Windows).
4. Expect: the job fails on GitHub; `baremetal runners list --all` shows the runner `finished` with
   execution `failed` and cleanup `ok`; its directory under `<data dir>/work/` is gone; Settings →
   Actions → Runners shows no leftover registration.
5. Repeat but kill the **baremetal** process (`kill -9`) while a job runs, then start it again:
   expect "cleaned leftovers from a previous run" in the log and no orphaned `Runner.Listener`
   process or leftover `work/<id>` directory (in-flight jobs are lost; this is the documented
   agent-restart limitation).

#### Scenario 8 (manual): second physical machine

> Requires distributed mode; **unverified on real hardware until you do this.** Both machines need the same binary version.

1. Controller machine: `mode: controller`, `controller.listen` set to an address the other machine can
   reach (trusted network only), pools for each platform.
2. `baremetal controller` on the first machine; `baremetal nodes invite` → token. Second machine:
   `baremetal join --token <token>`, then `baremetal run` (or install the service).
3. `baremetal nodes list` on the controller shows both nodes connected. Dispatch more concurrent jobs than the
   first machine can host and confirm that some jobs run on the second machine (job logs show its hostname)
   and that the second machine needed no GitHub credentials and no inbound port.
4. Disconnect the second machine's network during a job: the job keeps running locally; the controller marks
   the node disconnected immediately and stops counting it as capacity; reconnecting reconciles state.

#### Scenario 9 (manual): controller restart

> Distributed mode (agents survive a controller restart).

1. With one agent connected, dispatch a workflow with two jobs that `sleep 120`.
2. When both are `running`, stop the controller (`SIGTERM`) and start it again.
3. Expect: `baremetal runners list` still shows the same two runners (no new IDs), the jobs finish
   normally, and `GET /actions/runners` never shows more registered runners than jobs. In standalone mode a restart
   stops local runners (the agent is in the same process), so this scenario does not apply there.

### Reporting results

Record OS/arch, `baremetal version`, scenario outcomes and anything unexpected (redact secrets) in
the "Platform compatibility" issue template. Confirmed results belong in this document's evidence
table; until then the corresponding claims remain **unverified**.
