# Baremetal

**Turn the computers you already have into an autoscaling fleet of GitHub Actions runners. No Kubernetes.**

Baremetal watches a GitHub Actions *runner scale set*, starts **ephemeral** just-in-time runners on your
Linux, macOS and Windows machines when jobs are queued, runs **several jobs concurrently on one machine**
within resource limits you control, and cleans everything up afterwards. One static Go binary, MIT licensed.

Website: <https://baremetal.tools> (once DNS is connected) · Repository: <https://github.com/euskadi31/baremetal>

> **Status: pre-release (v0.x).** The core is implemented and heavily tested, but the end-to-end tests run against a
> *fake* GitHub service. Behaviour against real GitHub is verified only by an opt-in procedure
> ([docs/testing.md](docs/testing.md)). Try it on a **private test repository** first. See
> [Limitations](#limitations).

## Why

* Your Mac mini, a spare mini-PC and a Windows box are idle most of the day; hosted runners cost money and can't see your LAN.
* Kubernetes-based autoscalers are heavy for three machines.
* A single machine should run *many* jobs at once: Baremetal reserves CPU, memory and disk per runner and never oversubscribes.

## Features

* **Ephemeral runners**: each registration runs exactly one job, then disappears. Scale to zero when idle.
* **Resource-aware scheduler**: hard per-runner reservations, host reserves, optional explicit CPU overcommit, best-fit or least-loaded placement.
* **Official SDK, official runner**: uses `github.com/actions/scaleset` and the official `actions/runner` (checksum-verified, cached).
* **Executors**: `native` (Linux/macOS/Windows), `user` (dedicated account), `container` (Linux, Docker/Podman). See the [isolation comparison](docs/executors.md).
* **Crash-safe**: SQLite state, reconciliation with what nodes actually run, bounded retries, cleanup that is retried and never faked.
* **Distributed fleet**: remote agents over mutual TLS that dial out (no inbound port on agents), one-time enrollment tokens.
* **Several organizations, one fleet**: the same machines serve the CI of several organizations (or repositories), with capacity shared fairly between them (`baremetal init --add`).
* **Boring operations**: `init` wizard, OS services (systemd / launchd / Windows SCM), `status`, `doctor`, `--json` everywhere that lists things.

## Supported platforms

| Platform | Executors | Build | Runtime validation |
|---|---|---|---|
| Linux amd64 | native, user, container | yes | CI native tests |
| Linux arm64 | native, user, container | yes | CI native tests (arm64 runner) |
| macOS arm64 (Apple silicon) | native, user | yes | development machine + scheduled CI |
| macOS amd64 | native, user | yes | compiled only |
| Windows amd64 | native | yes | CI native tests |
| Windows arm64 | native | yes | **compiled only** |

"Compiled only" means it cross-compiles; it has not been run there. See [docs/testing.md](docs/testing.md).

## Quick start

```sh
# 1. install (verifies the SHA-256 checksum; installs to ~/.local/bin)
curl -fsSL https://baremetal.tools/install.sh | sh          # Windows: irm https://baremetal.tools/install.ps1 | iex

# 2. set up one machine for one repository (asks for a token, installs and starts a service)
baremetal init --github https://github.com/YOU/YOUR-REPO

# 3. use the runs-on value it prints
#      jobs:
#        build:
#          runs-on: baremetal-linux

# 4. watch it work
baremetal status
```

Until `baremetal.tools` is connected, install from [GitHub Releases](https://github.com/euskadi31/baremetal/releases)
([docs/installation.md](docs/installation.md)). Full walk-through, including a Mac mini + Linux + Windows fleet:
[docs/quickstart.md](docs/quickstart.md).

## How it works

```
GitHub scale set ──messages──► controller ──schedule──► agent ──► ephemeral runner (one job)
 (TotalAssignedJobs)         (SQLite state)            (per machine)
```

1. The controller registers one scale set per pool and listens to GitHub's message session.
2. `statistics.TotalAssignedJobs` is the demand signal; the scheduler picks nodes with enough free resources and reserves them atomically.
3. A JIT configuration is generated and the agent starts the official runner from a private copy of the verified distribution.
4. When the runner exits, its process tree is killed, its directory deleted, its reservation released and its registration reconciled.

Details: [docs/architecture.md](docs/architecture.md).

## Documentation

| | |
|---|---|
| [Quick start](docs/quickstart.md) | first install and the example fleet |
| [Installation](docs/installation.md) | installers, services, upgrades, uninstall, what changes on your system |
| [Configuration](docs/configuration.md) | every setting, defaults, validation, migrations |
| [Executors](docs/executors.md) | native / user / container compared; macOS and Windows notes |
| [GitHub authentication](docs/github-authentication.md) | PAT, GitHub App, permissions |
| [Architecture](docs/architecture.md) | scheduler, ledger, lifecycle, recovery |
| [Troubleshooting](docs/troubleshooting.md) | `doctor`, exit codes, common problems |
| [Development](docs/development.md) · [Testing](docs/testing.md) | build, test, CI, real-GitHub procedure |
| [Security](SECURITY.md) | threat model, isolation limits, public repository risks |

## Limitations

* **GitHub.com only.** No GitHub Enterprise Server.
* **Native and user executors are not security sandboxes.** Use them only for trusted workloads. **Do not run
  workflows from public repositories (pull requests from strangers) on native runners.** See [SECURITY.md](SECURITY.md).
* "Ephemeral runner" is ephemeral *registration*, not an ephemeral machine.
* **In-flight runners do not survive an agent restart** (they are killed and cleaned up). Drain a node first.
* No VM/microVM executor in V1; one active controller per scale set.
* The scale set SDK is a **public preview**; releases are **not code-signed or notarized**.
* Unvalidated so far: behaviour against real GitHub, the container executor with the real official image, the `user`
  privilege drop, Windows arm64, and a multi-machine fleet on real hardware.

## Contributing and security

[CONTRIBUTING.md](CONTRIBUTING.md) · [Code of conduct](CODE_OF_CONDUCT.md) · [Security policy](SECURITY.md)
(no private reporting channel is configured yet - read it before reporting).

## License

[MIT](LICENSE). Third-party licenses: [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
