# Changelog

All notable changes are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project follows
[Semantic Versioning](https://semver.org/) (pre-1.0: minor versions may break).

## [Unreleased]

No release has been published yet. The tree currently contains:

### Added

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
