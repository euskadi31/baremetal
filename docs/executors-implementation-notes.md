# Executor implementation notes (container and user)

Working notes for the docs owner; fold into `docs/executors.md`.

## Container executor (`internal/executor/container`)

Linux only. Uses the `docker` (or `podman`) CLI through argv arrays; no SDK.
`executors.container.runtime` is `auto` (docker, then podman), `docker` or `podman`.

### What the official image provides (verified from `actions/runner/images/Dockerfile`)

- Image: `ghcr.io/actions/actions-runner:latest` (multi-arch amd64 + arm64).
- The runner is extracted to `/home/runner` (`bin/Runner.Listener`, `run.sh`), `WORKDIR /home/runner`,
  `USER runner` (uid 1001). There is **no `ENTRYPOINT` or `CMD`**.
- The image sets `ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1` (runner log goes to stdout, which is what the agent
  parses for the "Listening for Jobs" / "Running job:" markers) and `RUNNER_MANUALLY_TRAP_SIG=1`, which
  only changes how `run.sh` traps signals.
- It contains a Docker CLI and `sudo` (NOPASSWD) for the runner user.

### Decisions

- **Entrypoint:** `--entrypoint /home/runner/bin/Runner.Listener ... run` (not `run.sh`). `run.sh` maps most
  failures to exit status 0, which would hide crashes, and adds nothing for ephemeral JIT runners.
  `--init` is used so SIGTERM from `docker stop` reaches the listener and children are reaped.
  Not exercised against the real (large) official image in this repo's tests; verified against a scripted
  image with the same layout. First real-image run is part of the real-GitHub E2E procedure.
- **JIT config:** passed as `-e ACTIONS_RUNNER_INPUT_JITCONFIG` (name only); the value is in the docker client's
  environment, so it is never in argv/`ps`/logs. It is still visible in `docker inspect` (container env) to
  anyone with access to the Docker daemon, and in the client process environment to the same OS user.
- **Hardening defaults:** `--cap-drop ALL`, `--security-opt no-new-privileges`, `--pids-limit 4096`
  (`pids_limit`), `--cpus`/`--memory` from the pool reservation with `--memory-swap` equal to memory (swap
  disabled so the limit is real), no `--privileged`, no host Docker socket. Verified on a real daemon:
  `CapEff:0000000000000000`, `NoNewPrivs:1`, `memory.max`, `pids.max`, `cpu.max` as configured.
  Consequence of `no-new-privileges` + `cap-drop ALL`: `sudo` inside the job fails (the image's NOPASSWD sudo
  cannot elevate). Standard `actions/setup-*`, checkout, build/test steps run as the unprivileged `runner`
  user and are unaffected. Workflows that `apt install` need a custom image or a different executor.
- **Workspace:** a named volume `baremetal-<id>` mounted at `/home/runner/_work` (not a host bind mount), so
  files owned by the container UID never land in the agent's work directory and cleanup does not depend on
  host ownership. A throwaway, network-less, cap-less helper container `chmod 0777` the new volume (it is
  root-owned; the runner user is uid 1001). Note: volume data lives under the engine's data root, so the
  disk reservation applies there, not to `node.work_dir`.
- **Naming/labels:** container and volume are `baremetal-<instance id>`; labels `baremetal.instance=<id>` and
  `baremetal.managed=true`. `Cleanup(id)` does `rm -f -v` + `volume rm -f`, treats "no such" as success, and
  reports real failures. `Orphans(ctx)` lists Baremetal containers for crash recovery.
- **Opt-ins (default off):** `privileged: true` and `mount_docker_socket: true` (also adds the socket's group
  via `--group-add`). Each logs a SECURITY warning at every runner start. Image references starting with `-`
  or containing spaces are rejected (argv-injection guard, also enforced in config validation).
- **Pull policy:** `executors.container.pull_policy`: `missing` (default; pull if not present), `always`, `never`.
- **Architecture:** `image inspect` must report `linux/<node GOARCH>`; otherwise Start refuses with a message
  naming both. No emulation, no silent fallback.
- **Process semantics:** `Done` closes only after the container is stopped and removed; the exit code comes from
  `docker inspect` (not the client's status, where 125-127 mean "CLI failed"); OOM kills are reported
  (`Signal: OOM`); if the attached client dies while the container still runs, the container is killed.
  `Stop(grace)` = `docker stop -t grace`, escalating to `docker kill` after grace+5s.

### Container actions / Docker-in-Docker

Workflows that use `container:`, `services:` or `uses: docker://...` need a Docker daemon the runner can talk to.
With the secure defaults this fails (no socket). Enable explicitly, understanding the trade-off:
`mount_docker_socket: true` gives jobs control of the *host* daemon (equivalent to root on the host);
`privileged: true` is similar. For trusted workloads only. Rootless Podman/Docker reduces the blast radius.

### Check()

Fails with `executor.ErrUnavailable` when: not Linux; no `docker`/`podman` binary; daemon unreachable
(`info` fails; message suggests starting it, the `docker` group, or `DOCKER_HOST`). A rootless engine is
detected from `info` and logged as a note.

### Known gaps

- The agent still clones the runner distribution into the instance directory for every executor; the container
  executor does not use it (wasted disk/time, harmless). A future optimization is to skip the clone.
- Not run against the real official image (size); see above.

## User executor (`internal/executor/user`)

Runs the native runner as an existing unprivileged account (`executors.user.account`) using
`syscall.Credential` (uid, gid, supplementary groups) via the native executor's `Wrap` hook. Linux and macOS.

- **Requires the agent to run as root** (euid 0). `Check` otherwise returns an `ErrUnavailable` error that says
  so and how to proceed. `CAP_SETUID`-only agents are not supported: cleanup of files created by the job
  (owned by the account) also needs root.
- Refuses accounts that resolve to uid 0 or gid 0; config validation also rejects `root`/`0`/`Administrator`.
  Never falls back to the agent's identity (the `Wrap` hook aborts the start on any validation error).
- Baremetal does not create the account. Example (Linux):
  `useradd --system --create-home --shell /usr/sbin/nologin baremetal-ci`.
- Ownership: before start, HOME and TMP are created and the whole instance directory (runner clone included) is
  `lchown`ed to the account; the work root gets `o+x` (search only) so the account can traverse to its
  instance. Parent directories above the work root must already be traversable by the account.
  Cleanup is done by the agent as root, so files the job created are removed regardless of ownership.
- `USER`/`LOGNAME` in the runner environment are set to the account (the filtered host environment could
  otherwise say `root`).
- Isolation: file permissions only. All runners on a node share the one account, kernel, network and process
  table. Not a sandbox.
- Windows: `Check` returns `ErrUnavailable` (not supported in this version; config validation rejects it).
- Account lookup uses `os/user` with an `id(1)` fallback (CGO-less macOS builds cannot use `os/user`).
- The real privilege drop is covered by `TestRealPrivilegeDrop`, which is skipped unless run as root
  (`sudo go test ./internal/executor/user/`); it was not run in the development environment.
