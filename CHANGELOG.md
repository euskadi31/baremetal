# Changelog

All notable changes are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project follows
[Semantic Versioning](https://semver.org/) (pre-1.0: minor versions may break).

## [Unreleased]

## [0.1.7] - 2026-12-26

### Fixed

* A process a job started outside the runner's process group outlived the job. On macOS, XCTest launches the app
  under test through launchd, so a UI test that hung or was cancelled left the app running from the deleted runner
  directory, where it could disturb the next UI tests. Before deleting a runner directory (after every job, and for
  leftovers when the agent starts), the agent now also kills every process whose program lies inside it (macOS and
  Linux).

## [0.1.6] - 2026-12-25

### Changed

* Each node decides how many jobs it runs at once. A pool no longer has a runner ceiling: it takes what its eligible
  nodes accept, from their free resources and their own `node.max_runners`, so adding a machine adds runners without
  touching the controller, and a machine that should run fewer jobs says so in its own configuration.
  `pools[].max_runners` is deprecated and ignored: a file that still sets it loads, and `config validate`, `doctor`
  and the service log say to remove it. `baremetal init --max-runners` now sets the machine's `node.max_runners`, and
  `init` no longer caps a new Linux pool at 4 runners.
* `status` shows each pool's `CAPACITY` (the runners its nodes accept right now, as advertised to GitHub) instead of
  `MAX`, and `status` and `nodes list` show each node's `MAX` (`auto` when only its resources bound it). `pools list`
  no longer has a `MAX` column. In JSON, a pool's `max_runners` becomes `capacity` and nodes gain `max_runners`. The
  `baremetal_pool_max_runners` metric is replaced by `baremetal_pool_capacity`.

### Fixed

* The documentation and `config validate` called Bazel's whole `--repository_cache` safe for `cache.limits`. Only its
  `content_addressable` directory is: its `contents` directory holds extracted repositories that output bases link
  to, and trimming it breaks builds.

## [0.1.5] - 2026-12-23

### Added

* `pools[].max_runners` is optional. Omitted (or `0`), a pool takes as many runners as its eligible nodes can host,
  each node bounded by its own `node.reserve` and `node.max_runners`: adding a machine adds runners without raising a
  ceiling on the controller. A set `max_runners` works as before. `status` and `pools list` show `auto`.

### Fixed

* `cache.limits` broke builds when it covered a build tool's working tree: deleting the least recently used files of
  a Bazel output base removed sources Bazel still believed fetched (`couldn't find file .../src/lib.rs`). A Bazel
  output base (`DO_NOT_BUILD_HERE`) or a Cargo target directory (`.rustc_info.json`) is now refused as a limit's path
  by `config validate`, and left whole, with a warning, when it sits inside a limited directory. The documentation now
  says which caches suit a limit (Bazel's `--disk_cache` and `--repository_cache`, `ccache`, `sccache`, `GOCACHE`)
  and which do not (output bases, Cargo `target`, `DerivedData`, `GOMODCACHE`, downloaded tools).
* macOS: `baremetal service restart` could leave the agent stopped (`Bootstrap failed: 5: Input/output error`):
  `launchctl bootout` returns before the old instance has exited, and loading it again meanwhile fails. `restart` now
  restarts the job in place (`launchctl kickstart -k`); `install`, `stop` and `uninstall` wait until launchd has
  unloaded it, and reinstalling a loaded agent loads the new definition again.
* A node drained with `nodes drain` received work again after a controller restart: the reconnecting node was
  registered as not draining. The stored flag now survives restarts and reconnects.

## [0.1.4] - 2026-12-22

### Fixed

* With several targets (`targets:`), runners never started on a remote node (`send start to node ...: invalid
  message: bad pool id`): the controller sent agents its `<target>/<pool>` pool ID, which they refuse. It now sends
  the pool name. Runners on the controller's own machine were not affected.
* Container executor with `mount_docker_socket`: jobs that use the host's Docker daemon (`container:`, `services:`,
  `docker run -v`, Compose bind mounts) name paths of the runner's workspace, which the daemon resolves on the host,
  where they did not exist. The workspace volume is now mounted at its own host path and the runner works there, so
  the job and the daemon see the same paths.

### Changed

* Dependencies: `google.golang.org/grpc` 1.86.0, `modernc.org/sqlite` 1.64.0, `github.com/golang-jwt/jwt/v5` 5.4.0,
  `golang.org/x/sys` 0.51.0, `golang.org/x/term` 0.49.0.

### Security

* Built with Go 1.27.5, which fixes six vulnerabilities of the standard library reported by govulncheck in
  `net/http`, `net/http/httputil`, `mime/multipart` and `encoding/json` (GO-2026-7037, GO-2026-7038, GO-2026-7039,
  GO-2026-7049, GO-2026-7051, GO-2026-7052), and with `golang.org/x/net` 0.64.0, which fixes GO-2026-7051 there too.

## [0.1.3] - 2026-12-10

### Added

* `cache.limits` keeps the shared caches of a machine (a Bazel disk cache, `~/Library/Caches/<tool>`, Xcode's
  `DerivedData`, ...) under a size: after every job and every 15 minutes, the agent deletes their least recently used
  files until they are back under the limit, instead of letting them fill the disk or wiping them. While jobs run,
  files used in the last hour are kept.

### Changed

* `join` installs and starts the OS service, like `init`: a machine joins a fleet with the single line printed by
  `nodes invite` (`curl ... | sh -s -- -- join --token ...`). `--no-service` keeps the previous behaviour. When the
  service needs rights the shell does not have (Windows, a system service), `join` stops before using the token.
* The first `nodes invite` on a machine set up by `init` turns it into the fleet's controller, after confirmation
  (`--yes`): it listens for agents on every interface, advertises its local network address (`--address` to
  override), keeps running jobs, and its service is restarted. The previous configuration is kept as `.bak`.
* `nodes invite` prints the ready-to-paste install line for Linux/macOS and Windows.
* macOS: installing the service explains that the LaunchAgent runs in the user's login session and how to start it
  at boot (automatic login); installing a LaunchDaemon warns that its jobs cannot run XCTest, the Simulator or the
  login keychain.

### Fixed

* A node's disk capacity follows its free space: agents report it with every heartbeat, instead of only the value
  measured at start-up. A node whose volume filled after it connected (for example with caches left by jobs) no
  longer receives runners it refuses every few minutes with "insufficient disk space"; it gets them again as soon as
  space is freed. The controller logs when a node stops, or starts again, having room for a pool's runner. Older
  agents keep their start-up capacity.
* `nodes list` shows the live disk capacity and last heartbeat of connected nodes (the in-process agent of a
  controller showed the time it connected).
* Sizes in the "insufficient disk space" error and in the unusable-node warning are readable (`1.6GiB`, not KiB).
* macOS: `service start`/`restart` on a service that is not installed in that scope says so with the install
  command, instead of launchd's "Bootstrap failed: 5: Input/output error".

## [0.1.2] - 2026-11-30

### Fixed

* macOS LaunchDaemon: the data directory comes from the `--config` file (not root's home under `sudo`), the daemon
  gets that account's `HOME` and `BAREMETAL_DATA_DIR`, and the data directory is handed to the `--run-as` account.
  Starting, stopping or removing an installed daemon no longer requires `--run-as`.
* `service status` reports autostart correctly for a service that is installed but not loaded yet, and says when
  launchd will start it.
* The automatic disk reserve is at most a fifth of the free disk: a fixed 20 GiB left small disks offering nothing
  to runners, so jobs waited forever. The controller now logs a warning when a node cannot host a single runner of
  a pool it could serve.
* `status` and `nodes list` show memory and disk in readable units (`28.2GiB`); JSON output stays exact.

## [0.1.1] - 2026-11-30

### Fixed

* `curl ... | sh -s -- -- init ...`: the installer gives `baremetal` the terminal, so `init` can prompt for the
  token (it failed with "running non-interactively").
* Agent: Started is always reported before an early Ready; recent events are replayed after a reconnect so a
  runner's outcome is not lost during a network cut.

### Changed

* `init` links to GitHub's fine-grained token form pre-filled with the resource owner, expiry and the single
  permission needed (the name is left for you to choose), and shows memory and disk in readable units.

## [0.1.0] - 2026-11-30

First release.

### Added

* **Several GitHub targets on one fleet**: a top-level `targets` list lets one controller serve several
  organizations or repositories with the same pools and machines (one scale set per pool and target, shared
  per-node reservations, per-target credentials or inherited `github.auth`, `pools[].targets` to restrict a pool).
  Capacity is shared fairly between the targets of a pool. `baremetal init --add` adds a target to an existing
  configuration; `status`, `pools list`, `doctor` and `uninstall --delete-scale-sets` handle every target.
* `controller.local_agent` lets a controller started by the OS service also run jobs (like
  `baremetal controller --local-agent`).
* **Single-host autoscaler** (standalone mode): controller and local agent in one process, scale sets created or
  reused idempotently, official scale set SDK (`github.com/actions/scaleset` v0.5.0) behind an internal adapter,
  demand from `statistics.TotalAssignedJobs`, ephemeral JIT runners, several concurrent jobs per machine within
  resource limits, scale-to-zero, bounded retries with exponential backoff and jitter.
* Resource ledger with atomic, expiring reservations; deterministic scheduler (`least-loaded` default,
  `best-fit`); explicit-only CPU overcommit; node draining.
* Runner lifecycle state machine with separate execution and cleanup outcomes; cleanup failures are reported and
  retried, never marked successful.
* Official runner distribution download with SHA-256 verification, safe archive extraction and a per-version,
  per-platform cache.
* Executors: `native` (Linux, macOS, Windows; process groups on Unix, Job Objects on Windows), `user` (Linux, macOS;
  best effort), `container` (Linux, Docker/Podman; hardened defaults).
* SQLite persistence (pure Go, WAL) with embedded migrations and restart recovery.
* Versioned YAML configuration with strict parsing, aggregate validation, environment overrides and a migration
  mechanism (schema v1).
* Redacting structured logging, restricted credential files, optional Prometheus endpoint.
* CLI: `run`, `status`, `nodes list|drain`, `pools list`, `runners list`, `logs`, `config validate`, `version`,
  `init`, `doctor`, `uninstall`, `service install|start|stop|restart|status|uninstall`; distributed mode commands
  `controller`, `agent`, `join`, `nodes invite` (mutual TLS enrollment).
* Installers (`scripts/install.sh`, `scripts/install.ps1`) with checksum verification; GoReleaser configuration;
  GitHub Actions CI, platform and release workflows; static website for baremetal.tools.
* Opt-in real GitHub end-to-end suite (`test/realgithub`, build tag `realgithub`).

### Known limitations

* GitHub.com only; one active controller per scale set.
* In-flight runners are not re-adopted after an *agent* restart (they are killed and cleaned up).
* No VM/microVM/sandbox executor; `native` and `user` are not security sandboxes.
* Behaviour against real GitHub, the container executor against the real official image, the `user` privilege drop,
  Windows arm64 and distributed mode on multiple physical machines have **not** been validated (see
  [docs/testing.md](docs/testing.md)).
* Releases are not code-signed or notarized.

[Unreleased]: https://github.com/euskadi31/baremetal/commits/main
