# Troubleshooting

Start with the two commands that explain most problems:

```sh
baremetal doctor        # read-only checks, each with a concrete fix; exit 1 if anything failed
baremetal status        # what the controller is doing right now
```

`doctor` checks (read-only, creates nothing): configuration, data directory, disk space,
platform support, GitHub credentials and API permissions, GitHub connectivity, the runner
distribution cache, runner dependencies, executors (e.g. Docker/Podman reachable),
macOS (Xcode command line tools, GUI session, `caffeinate`), Linux (systemd), Windows
(administrator rights, interactive desktop), the OS service state, controller exposure
(non-loopback listen address), controller reachability and node certificates.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | success |
| `1` | general failure (also: `doctor` found a failed check) |
| `2` | invalid usage or configuration (`config validate`, bad flags, missing config file) |
| `3` | controller state not available (`status`, `runners list`, ... before the controller ever ran) |
| `4` | GitHub authentication or permission problem |

All read-only listing commands support `--json`; colour is never emitted.

## Symptoms

### `Error: configuration file ... not found`
Run `baremetal init --github <url>` first, or pass `--config`. Exit code `2`.

### `invalid configuration (N problem(s))`
Every problem is listed with its path. Typical: unknown key (typo), `microvm`/`vm`/`sandbox`
executor ("reserved for a future release"), a negative `node.max_runners`, a pool `container`
executor on a non-Linux pool, `cache.persistent_paths` inside `node.work_dir`.

### Exit code 4 / "github authentication failed"
Token missing, expired, wrong scope, or unable to see the repository. See
[github-authentication.md](github-authentication.md). `baremetal doctor` shows which.

### Jobs stay queued and no runner starts
1. `baremetal status`: is the controller running and the pool `GITHUB connected`?
2. Is `runs-on:` exactly the pool's `RUNS-ON` value (`baremetal pools list`)?
3. Is the node connected and not draining (`baremetal nodes list`)? A node whose free
   resources are below one runner's reservation cannot host work - the scheduler never
   oversubscribes, so jobs wait.
4. Repeated provisioning failures put a `(pool,node)` in backoff (5 s growing to 5 min):
   look at "Recent failed provisioning attempts" in `status` and `baremetal logs`.

### A runner starts but never takes a job
It is stopped after `runner.registration_timeout` (default 2 m) if it never becomes
ready. `baremetal logs <runner-id>` shows the runner's last output. On Linux the official
runner needs system libraries (ICU, OpenSSL); `doctor` reports "runner dependencies".

### "refusing to run workflows from a PUBLIC repository on a non-isolated executor"
By design. Read [SECURITY.md](../SECURITY.md#public-repositories). If you accept the risk
for a trusted setup, set `security.allow_native_on_public_repo: true`.

### Jobs using `container:`, `services:` or `docker://` fail on a container pool
The secure defaults give the job no Docker daemon. See
[executors.md](executors.md#container-actions-services-and-docker-in-docker) for the explicit,
risky opt-ins.

### `sudo` fails inside a container job
`no-new-privileges` plus dropped capabilities make it impossible by design; use a custom
image with the tools preinstalled or a different executor.

### `runner exited with code N before becoming ready`
Look at `baremetal logs <runner-id>`. Common: wrong architecture image, missing runner
dependencies, disk full (`insufficient disk space` - the agent refuses to start runners
when free space would fall below the reservation plus 1 GiB), a stale/consumed JIT
configuration.

### Cleanup errors in `status`
"Runners with cleanup errors (will be retried)": the agent could not delete an instance
directory (a process still holds files, antivirus on Windows, ...). It retries with backoff
and the runner's resources stay **reserved** until cleanup succeeds - a failed cleanup is
never reported as success. Find the cause in `baremetal logs`.

### Another instance is already running
Two instances cannot share a data directory (file lock); a second controller for the same
scale set would also conflict at GitHub. Stop the first (`baremetal service stop`).

### Jobs died after I restarted the agent/service
Expected: in-flight runners are not re-adopted after an **agent** restart ([architecture](architecture.md#the-agent-internalagent)).
Drain first (`baremetal nodes drain`) and wait for `runners list` to be empty.

### macOS: Simulator / `xcodebuild` / signing fails as a service
Run Baremetal as a **LaunchAgent in a logged-in session**, not a daemon; set
`executors.native.home` to the real home; unlock the keychain your workflow uses. See
[executors.md](executors.md#macos-notes-mac-mini-and-similar).

### Windows: UI automation or an installer needing a desktop fails
Windows services have no interactive desktop. Run Baremetal in a logged-in session for such jobs.

### Windows: stopping takes effect immediately and kills the job
There is no graceful stop signal for a Windows service; stopping terminates the runner's Job Object.

### Collecting information for a bug report
`baremetal version`, `baremetal doctor --json`, `baremetal status --json`, `baremetal logs -n 200`,
`baremetal logs <runner-id>`. They are redacted, but check before posting. Never post
tokens, JIT configurations, private keys or enrollment tokens.
