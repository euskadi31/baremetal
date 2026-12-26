# Executors

An **executor** decides how a runner process is launched and supervised. Pick one per
pool with `executor:`. Baremetal never silently falls back to a weaker isolation
level: if the configured executor is unavailable on a node, the pool is refused with
an explicit error.

> **Ephemeral registration is not an ephemeral machine.** Every runner registers with
> GitHub just-in-time, runs exactly one job and is removed. But the *host* is the same
> one for the next job. Baremetal deletes the runner's directory, temp files, HOME and
> credentials, and kills its process tree; it does **not** and cannot undo changes a job
> made elsewhere on the machine (installed packages, files outside the work directory,
> launched daemons, modified global config, shared Docker images, ...).

## Comparison

| | `native` | `user` | `container` | `sandbox` / `microvm` / `vm` |
|---|---|---|---|---|
| Status | **implemented** | implemented (best effort) | implemented, **Linux only** | **not implemented** - rejected by config validation |
| Platforms | Linux, macOS, Windows | Linux, macOS (not Windows) | Linux | - |
| Runs jobs as | the agent's user | an existing, dedicated unprivileged account | the unprivileged `runner` user in a container | - |
| Needs | nothing | the agent running as **root** to switch accounts | Docker or Podman | - |
| Filesystem separation | per-runner directories only | + file permissions between account and agent | container filesystem + a fresh volume per runner | - |
| Resource limits | reservations used for **scheduling only** | same as native | **enforced** (`--cpus`, `--memory`, pids) | - |
| Process-tree kill | yes (process group / Job Object) | yes | yes (container stop/kill) | - |
| Security boundary | **none** | file permissions only | shared-kernel container | VM/microVM would be a real boundary |
| Use for | trusted workloads you own | trusted workloads, least privilege | the Linux default when a runtime exists; semi-trusted code | future |

**Process-level separation is not a secure sandbox.** None of the implemented executors
should run untrusted code (for example workflows triggered by pull requests from
strangers on a public repository). Containers share the host kernel; a kernel or
container-runtime escape defeats them. See [SECURITY.md](../SECURITY.md).

## `native`

Runs the official runner (`bin/Runner.Listener run`) directly as an OS process of the
agent's user, from a private copy of the verified distribution.

* Separate instance directory, `HOME` and temp directory per runner (`HOME` overridable
  with `executors.native.home`).
* The environment is a **filtered** copy of the agent's: `BAREMETAL_*`, GitHub tokens
  and any stale JIT configuration are never forwarded; add names with
  `env_passthrough`, prepend directories with `extra_path`.
* The JIT configuration is passed through the process **environment**
  (`ACTIONS_RUNNER_INPUT_JITCONFIG`), never on the command line.
* Supervision: Unix: the runner leads its own process group and the whole group is
  signalled (SIGTERM, then SIGKILL after `stop_grace`); leftovers are killed when the
  runner exits. A job can also start processes outside that group: on macOS, XCTest
  launches the app under test through launchd, and any job can call `setsid`. So before
  deleting the runner directory, the agent also kills every process whose program lies
  inside it (macOS and Linux). A process started from a program elsewhere (a build
  server under the account's caches, a system tool) that left the group is not stopped;
  that is a documented limit of process-level supervision.
* Windows: each runner is placed in a **Job Object** with kill-on-close, so Windows
  terminates the whole tree if the agent dies. Caveats: a short window exists between
  process creation and job assignment (the runner starts no workflow processes until it
  receives a job, long after); a Windows service has no console, so there is **no
  graceful stop signal** - stopping a runner terminates the job object immediately.
* Not a sandbox. Jobs can read anything the agent's user can read.

### macOS notes (Mac mini and similar)

* Default concurrency is **one** heavy runner (Xcode builds and simulators are memory
  and CPU hungry); `init` proposes a single runner owning most of the machine.
* **GUI session.** Simulator tests, UI tests and anything using the window server need a
  logged-in graphical session. Run Baremetal as a **launch agent** in that user's session
  for such workflows; a **launch daemon** (system boot, no login) cannot run all Xcode
  workloads. Pick the mode per machine; see [installation.md](installation.md).
* **HOME.** By default each runner gets its own `HOME`, which isolates caches but breaks
  workflows that depend on the real home (login keychain, `~/Library/Developer`
  simulators, Xcode derived data reuse). Set `executors.native.home` to the user's real
  home on a single-runner Mac. With `node.max_runners: 1` on that Mac sharing one `HOME`
  is safe; with more runners it is not.
* **Code signing.** Certificates and provisioning profiles live in a keychain. A service
  cannot unlock the login keychain interactively; use a dedicated keychain that your
  workflow creates/unlocks from secrets, or unlock the login keychain for the session.
  Baremetal does not manage signing identities.
* **Sleep.** `executors.native.caffeinate: true` wraps each runner in `caffeinate -i` while
  it runs. Baremetal never changes system sleep settings permanently.
* Run as a normal (non-administrator) user. Seatbelt/`sandbox-exec` is not used and is not
  a supported isolation backend.

### Windows notes

* Run Baremetal as a service under a **dedicated local account** (not an administrator).
  A Windows service has **no interactive desktop**: jobs that need a visible desktop (UI
  automation, some installers) cannot run under a service; run Baremetal in a logged-in
  session instead.
* Hyper-V is not required. Windows arm64 builds exist but are **not validated at
  runtime**.

## `user`

The same as `native`, but the runner process runs as an **existing** unprivileged account
named by `executors.user.account`, using standard OS credentials (uid/gid/groups).

* **Requires the agent to run as root** (euid 0) so it can switch accounts and delete
  files the job created. Otherwise the executor reports itself unavailable and says why;
  it never silently runs jobs as the agent's own identity. Accounts resolving to uid 0 or
  gid 0 are refused (`root` is also rejected by config validation).
* Baremetal does not create the account. Linux example:
  `useradd --system --create-home --shell /usr/sbin/nologin baremetal-ci`.
* The account must be able to **reach `node.work_dir`**: every directory above it needs
  search (`x`) permission for that account. The default work directory is inside the
  private data directory (mode `0700`), which Baremetal does not widen, so set a separate
  one, for example `node.work_dir: /var/lib/baremetal-work` (Baremetal adds `o+x` to the work
  directory itself, nothing more). Otherwise runners are refused with a message naming the
  directory to fix.
* Isolation is file permissions only: all runners on the node share the one account, the
  kernel, the network and the process table.
* Not available on Windows in this version.
* The real privilege drop test (`TestRealPrivilegeDrop`) only runs as root. It has been
  run as root in a Linux container (`golang:1.27.4`, linux/arm64), not on a physical Linux
  host or macOS: validate it on your hardware (`sudo go test ./internal/executor/user/`).

## `container` (Linux)

Runs the official runner inside an OCI container using the `docker` (or `podman`) CLI
(`executors.container.runtime`: `auto`, `docker`, `podman`).

* Image: `ghcr.io/actions/actions-runner:latest` by default (multi-arch). Use your own with
  `executors.container.image` or per pool `image:`. The image's architecture **must**
  match the node (`linux/<arch>`); otherwise the start is refused naming both - no
  emulation, no fallback. `pull_policy`: `missing` (default), `always`, `never`.
* Hardened defaults: unprivileged, **all capabilities dropped**, `no-new-privileges`,
  process limit (`pids_limit`, default 4096), CPU and memory limits from the pool's
  per-runner reservation with swap disabled so the memory limit is real, **no host Docker
  socket**, not privileged, `--init`.
* Entry point is `Runner.Listener run` (not `run.sh`, which hides crashes behind exit 0).
* The JIT configuration is passed by environment variable name only, so it is not in
  `ps` or logs; it remains visible to anyone with access to the Docker daemon
  (`docker inspect`) and to the agent's OS user.
* Workspace: a named volume per runner (`baremetal-<id>`), removed with the container.
  Volume data lives under the engine's data root, so the disk reservation applies
  there, not to `node.work_dir`.
* Consequence of the hardening: `sudo` inside the job fails. Standard setup actions,
  checkout, build and test steps run as the unprivileged `runner` user and are
  unaffected; workflows that `apt install` need a custom image or a different executor.

### Container actions, services and Docker-in-Docker

Workflows using `container:`, `services:` or `uses: docker://...` need a Docker daemon the
runner can reach. With the secure defaults this **fails** and the diagnostics say so.
Opt in explicitly, understanding the trade-off, for trusted workloads only:

```yaml
executors:
  container:
    mount_docker_socket: true   # jobs control the HOST daemon: equivalent to root on the host
    # privileged: true          # similar blast radius
```

Each opt-in logs a security warning at every runner start. Rootless Docker/Podman reduces
the blast radius.

With `mount_docker_socket`, the jobs' containers are created by the **host** daemon, which
resolves every path on the host: a job container's workspace (`container:`), `docker run -v`
and Compose bind mounts name paths of the runner. Baremetal therefore mounts the runner's
workspace volume at its own host path (its `Mountpoint`, e.g.
`/var/lib/docker/volumes/baremetal-<id>/_data`) and sets the runner's work folder there (the
`workFolder` of the JIT configuration): the workspace has the same path for the runner and for
the daemon. Paths outside the workspace (the runner's home, `/tmp`) still exist only in the
runner's container.

### Limits of this implementation

* The agent still clones the runner distribution into the instance directory for every
  executor; the container executor does not use that copy (wasted disk and time, harmless).
* The container executor has been verified against a real Docker daemon with a scripted
  image of the same layout; it has **not** been run against the real (large) official image
  in this repository's tests. The first real run is part of the procedure in
  [testing.md](testing.md).

## Choosing

| Situation | Recommendation |
|---|---|
| Your own private repositories, a Mac mini for Xcode | `native` (launch agent for GUI work) |
| Your own private repositories on Linux | `container` if Docker/Podman is available, else `native` or `user` |
| Linux box that also holds personal data / LAN services | `container` at least; consider not sharing it with CI at all |
| **Public repository with outside contributors** | none of these is a safe sandbox. Do not use native/user; see [SECURITY.md](../SECURITY.md) |

`baremetal init` requires an explicit acknowledgment before attaching a `native` or `user`
pool to a public repository, and the controller refuses to start such a configuration
unless `security.allow_native_on_public_repo: true` is set.
