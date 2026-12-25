# Architecture

Baremetal is a **modular monolith**: one Go executable (`baremetal`) that can run as
a **controller**, an **agent**, or both in one process (**standalone**). There is no
Kubernetes, no message bus, no external database.

```
                       GitHub (github.com)
                  scale set message sessions  ▲  JIT runner configs
                              │               │
┌─────────────────────────────▼───────────────┴───────────────────────────┐
│ controller                                                              │
│  github adapter ──► per-pool listener ──► reconcile ──► scheduler       │
│  (official SDK)       (TotalAssignedJobs)    │            │             │
│                                              ▼            ▼             │
│              SQLite state ◄──── lifecycle state machine + ledgers       │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │ fleet protocol (commands ↓ / events ↑)
              in-process pipe   │   or gRPC + mutual TLS (distributed mode)
                ┌───────────────┴───────────────┐
                ▼                               ▼
          agent (local)                    agent (remote machines)
   dist cache · executor · supervision · cleanup
          │
          ▼
   official actions/runner process (one job, then exits)
```

## Packages

| Package | Responsibility |
|---|---|
| `cmd/baremetal` | Cobra CLI, exit codes. |
| `internal/app` | Wiring for each operating mode; `init`, `doctor` logic. |
| `internal/controller` | GitHub sessions, demand → capacity, placement, lifecycle tracking, persistence, reconciliation. |
| `internal/scheduler` | Pure, deterministic placement and capacity maths. No I/O. |
| `internal/resources` | Units, host detection, the reservation **ledger**. |
| `internal/runner` | Runner lifecycle **state machine**, official distribution download/verify/cache/extract. |
| `internal/agent` | Per-machine supervision: provision, run, stop, clean up, recover. |
| `internal/executor/{native,user,container}` | How a runner process is launched and supervised. |
| `internal/fleet` | The controller↔node protocol as Go types, plus the in-process link. |
| `internal/github` | The **only** importer of `github.com/actions/scaleset` (pinned v0.5.0, public preview). |
| `internal/storage` | SQLite (pure Go driver), migrations. |
| `internal/config` | YAML schema, defaults, validation, migrations. |
| `internal/observability` | `slog` setup, secret redaction, rotating log file. |
| `internal/secrets`, `internal/platform` | Credential files; OS locks. |
| `internal/enrollment`, `internal/rpc`, `proto/` | Distributed mode: CA, enrollment tokens, gRPC over mutual TLS (see below). |

The SDK is encapsulated behind `internal/github` so that SDK updates do not
propagate into the scheduler or agent. Baremetal does **not** re-implement the scale
set protocol over raw HTTP.

## The control loop

1. The controller registers (or reuses, by name) one **scale set** per pool, idempotently.
2. For each scale set it opens a **message session** through the official `listener`.
   Every message is acknowledged only **after** it was handled; if handling fails the
   session is torn down and GitHub redelivers the message, so handlers are idempotent.
   Session failures reconnect with exponential backoff and jitter.
3. Demand is **`statistics.TotalAssignedJobs`** from each message - never derived from
   counting individual job messages. When a long poll returns nothing, the last known
   statistics are replayed so the controller keeps converging.
4. All `JobAvailable` jobs are acquired (`AcquireJobs`); GitHub owns final assignment,
   Baremetal owns capacity and placement.
5. `reconcilePool` computes what to do (see below), reserves resources atomically,
   and launches provisioning in bounded goroutines. With several GitHub targets, each pool
   exists once per target (ID `<target>/<pool>`, its own client, session and scale set), and
   the copies of a pool are planned together: free capacity goes one runner at a time to the
   copy with the fewest active runners (max-min fairness), so one organization cannot starve
   the others. Every runner is generated, and deregistered, through its own target's client.
6. The **capacity advertised to GitHub** (`maxCapacity` of each poll) is
   *existing runners + additional runners the fleet can really host right now*, capped
   by the pool maximum. A node that goes offline stops contributing immediately.

## Scheduler (`internal/scheduler`)

Pure functions, identical inputs ⇒ identical decisions.

* **Desired runners** = `TotalAssignedJobs + min_idle`, with a safety net of 1000. A pool has
  no runner ceiling: placement bounds it, because each node decides how many runners it accepts
  (its free resources and its own `node.max_runners`).
* **Scale up** = `desired - current` where *current* counts runners that are reserved,
  preparing, starting, ready or running. An exited runner whose job GitHub still counts
  (its `JobCompleted` message has not arrived; bounded by a 2-minute grace) is not
  replaced - otherwise every job end would spawn a wasted runner.
* **Placement** of each new runner:
  1. *Eligibility*: node online, not draining, OS/arch match, executor available, in the
     pool's `nodes` list, `node_selector` labels match, a free slot, and **free
     resources ≥ the pool's per-runner reservation**.
  2. *Strategy*: `least-loaded` (default; spreads work: most headroom left after
     placement) or `best-fit` (packs: least headroom left). Ties break on node ID.
* **Plan** places a whole burst against a private copy of node state, so one decision
  never targets the same free space twice.
* **Scale down** only ever selects **idle** (`ready`) runners that have been idle at
  least `idle_grace`, oldest first. A runner that is executing a job is never terminated
  because desired capacity decreased.
* **Failure circuit breaker**: after a provisioning failure the `(pool, node)` pair is
  skipped for an exponentially growing, capped interval (5 s → 5 min), reset by the
  next successful registration. GitHub-side failures back off the whole pool. There is
  no infinite retry loop.

## Resource model and ledger (`internal/resources`)

Per node: capacity = host − configured reserves; optional logical-CPU overcommit
(explicit, off by default); memory and disk are never overcommitted; optional
`max_runners` (how many runners this node accepts at once, decided by the node itself and
advertised to the controller; `0` = bounded by resources only); draining flag.

A **reservation** has an owner (the runner instance), a unique ID, a state and an
expiry. It starts **held** (expires after 2 minutes unless confirmed - this covers JIT
generation and delivery of the start command) and becomes **active** once the node
accepted the command. `Reserve` checks and claims under one mutex and does no I/O, so
two simultaneous scale-up events cannot claim the same resources (tested with 200
racing goroutines). `Release` is idempotent so cleanup can be retried safely. No
global lock is held during network calls, downloads or process start.

## Runner lifecycle (`internal/runner/state.go`)

```
pending → reserved → preparing → starting → ready → running → stopping → cleaning → finished
              │          │           │         │        │         │          │
              └──────────┴───────────┴─────────┴────────┴─────────┴──► failed ─► cleaning
                                                                  lost ◄── (node unreachable)
                                                     cleaning ──► cleanup_failed ─► cleaning (retry)
```

Transitions are validated; events from nodes are applied **monotonically** along the
canonical path, so duplicated or reordered notifications (reconnects, redelivery)
cannot move a runner backwards. Execution and cleanup outcomes are tracked
**separately**: a runner process exiting is not evidence that the job succeeded, and a
failed cleanup is reported (`cleanup_failed`), retried with backoff and never marked
successful. The reservation is released only when cleanup succeeded.

Runners are **ephemeral**: JIT configuration, one job, deregistration. A completed
registration is never reused. After a runner finishes, the controller also removes its
GitHub registration (idempotent) to reconcile stale ones left by crashes.

## The agent (`internal/agent`)

Per runner: check free disk → obtain the verified distribution → create a private
instance directory (`<work_dir>/<id>/`) → clone the distribution into it (APFS
copy-on-write on macOS, plain copy elsewhere) → start the executor with the JIT
configuration in the **environment** (never argv) → watch output for the runner's
`Listening for Jobs` / `Running job:` markers (with a liveness fallback) → on exit kill
leftovers, delete the instance directory, run executor cleanup → emit events.

* Output is redacted before it is stored; on exit a bounded tail of the log and the exit
  outcome are preserved in `<data_dir>/diagnostics/<runner>.log`.
* Cleanup only ever deletes paths strictly inside `work_dir` (`within` guard, symlinks
  not followed) and copes with read-only trees (Go module cache, Gradle).
* The environment given to jobs is a filtered copy of the host's: Baremetal and GitHub
  credentials are never forwarded; `HOME`/`TMP` point at per-runner directories unless
  `native.home` says otherwise.
* On start (`Recover`) the agent removes instance directories and orphaned runner
  processes left by a previous run.

> **Limitation - agent restart.** In-flight runners are **not** re-adopted after the
> *agent process* restarts: `Recover` kills orphans and cleans their directories, so a
> job that was running when the agent died or was restarted fails on GitHub and is
> re-queued by GitHub's own retry policy only if the workflow allows it. Drain a node
> (`baremetal nodes drain`) and let jobs finish before restarting or upgrading it.
> A **controller** restart, in contrast, is safe: agents keep supervising (distributed
> mode) and the restarted controller counts the runners that already exist.

## Persistence and recovery (`internal/storage`)

SQLite in WAL mode (pure Go driver, `CGO_ENABLED=0`): scale sets, node registrations,
runner instances, reservations, provisioning attempts, lifecycle transitions,
enrollment tokens (hashed), meta (published status). Embedded append-only migrations.

On controller start: active runners are reloaded; runners that were merely `reserved`
(start command never sent) are failed and their GitHub registration removed; the rest
wait for their node's first report. Node **reports** drive reconciliation:

* tracked by the controller but missing on the node (after a grace period) → finalized
  as lost, resources released, registration removed;
* present on the node but unknown to the controller → **orphan**, told to stop;
* present on both → state is synchronized.

A node unreachable longer than 5 minutes has its runners marked `lost` (they stop
counting as capacity so work can move elsewhere) but keeps their reservations until it
returns. A runner stuck in `preparing`/`starting` longer than `registration_timeout`
is stopped and counted as a node failure.

## Fleet protocol (`internal/fleet`)

Narrow on purpose: the controller may send only `StartRunner` and `StopRunner`
(well-defined lifecycle operations - **no remote shell, no arbitrary command
execution**); nodes send events (`preparing`, `started`, `ready`, `running`, `exited`,
`cleaned`, `cleanup_fail`, `start_failed`) and periodic inventory reports. Standalone mode
uses an in-process pipe; distributed mode carries the same types over gRPC.
A node only ever receives the short-lived JIT configuration it needs - never GitHub
credentials.

## Distributed mode

The same controller and agent code runs over gRPC with **mutual TLS** instead of the in-process pipe
(`internal/rpc`, `internal/enrollment`, `proto/`).

* `baremetal controller` serves one endpoint (`controller.listen`, **loopback by default**); `--local-agent`
  also runs an agent on the controller machine. `baremetal agent` (or `baremetal run` with an agent-mode config)
  runs a remote agent. **Agents always dial out**: no inbound port is needed on agent machines.
* **Enrollment**: `baremetal nodes invite` creates a one-time token (default lifetime 1 h, at most 7 days;
  single-use; revocable with `baremetal nodes revoke-invite`; only its hash is stored; shown once). The token embeds
  the controller's address and CA certificate; `baremetal join --token ...` verifies the controller against that CA
  *before* sending the secret, then receives its own client certificate. A re-join needs a fresh token and
  `--force`.
* The controller keeps a private CA under `<data_dir>/pki/controller` (created on first use); each agent keeps its
  identity under `<data_dir>/pki/agent` (owner-only permissions) and **no GitHub credentials**.
* Agents send heartbeats and a full inventory report every 10 s, with the capacity they offer now (free disk
  changes while a node runs); the controller treats a node that stops reporting
  for 45 s as offline (it immediately stops contributing capacity), reconnects use exponential backoff, and the first
  report after a reconnect reconciles state (adopt, mark lost, or stop orphans, as above). While the controller is
  unreachable an agent keeps supervising the jobs it already runs.
* The controller can only send `StartRunner` / `StopRunner`; an agent never executes anything from an
  unauthenticated controller.

> **Verification status.** Distributed mode is covered by automated tests that start a controller and several agents
> on **one machine** over real mutual-TLS gRPC (`test/distributed`: enrollment, certificate validation, spreading
> work, controller/agent restart, lost connection, draining). It has **not** been validated across two physical
> machines or over a real network: see the manual scenario 8 in [testing.md](testing.md).

## Platform code

OS-specific code uses `go:build` tags: host detection (`sysctl`, `/proc/meminfo`,
`GlobalMemoryStatusEx`), process-tree control (process groups on Unix; **Job Objects**
with kill-on-close on Windows), file locks, APFS cloning. The binary is built with
`CGO_ENABLED=0` for all six release targets.

## Extension points

`executor.Executor` is the isolation seam. `sandbox`, `microvm` and `vm` executors would
be additional implementations; they are not implemented and the configuration rejects
them explicitly.

## Known limitations

* GitHub.com only (no GitHub Enterprise Server).
* One active controller per scale set; no controller HA.
* Ephemeral *registration* does not mean an ephemeral *machine*: the host persists.
* In-flight runners do not survive an agent restart (above).
* The scale set SDK is a public preview; behaviour against real GitHub is verified only
  by the opt-in procedure in [testing.md](testing.md).
