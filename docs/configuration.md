# Configuration reference

Baremetal reads one YAML file. `baremetal init` writes it for you; you only edit
it to tune limits or add pools. Check any edit with:

```sh
baremetal config validate          # exit code 2 when invalid; --json for machines
```

Where the file lives (first match wins): `--config PATH`, `$BAREMETAL_CONFIG`, then
`<data dir>/config.yaml`. The default data directory is:

| OS | Default `data_dir` |
|---|---|
| Linux | `$XDG_DATA_HOME/baremetal` or `~/.local/share/baremetal` |
| macOS | `~/Library/Application Support/Baremetal` |
| Windows | `%LOCALAPPDATA%\Baremetal` |

`BAREMETAL_DATA_DIR` overrides it.

Parsing is **strict**: an unknown key is an error (so a typo such as `max_runner:`
is caught instead of silently ignored). Validation reports **all** problems at once,
each with its path, e.g. `pools[1].executor: "microvm" is reserved for a future
release and is not implemented`.

**Never put secrets in this file.** GitHub credentials are referenced by file path or
environment variable name (see [github-authentication.md](github-authentication.md)).

## Minimal example

```yaml
version: 1
github:
  url: https://github.com/euskadi31/baremetal   # repository scope
pools:
  - name: baremetal-linux
    runner: { cpu: "2", memory: 4GiB, disk: 20GiB }
```

Everything else takes the defaults below. A workflow then uses
`runs-on: baremetal-linux`.

## Units

* **Memory / disk**: `512MiB`, `8GiB`, `16G` (binary), `1GB` (decimal), or a bare number
  of bytes. A single letter or `Xi` suffix is binary (`1G` = `1GiB`), an `XB` suffix is decimal.
* **CPU**: whole or fractional cores (`2`, `0.5`) or millicores (`500m`).
* **Durations**: Go syntax (`30s`, `2m`, `1h`).

## Schema

### Top level

| Key | Default | Notes |
|---|---|---|
| `version` | `1` | Schema version. See [Versioning and migration](#versioning-and-migration). |
| `mode` | `standalone` | `standalone`, `controller` or `agent`. Overridable with `baremetal run --mode`. |
| `data_dir` | per OS (above) | Holds `state.db`, logs, diagnostics, caches, secrets. |

### `log`

| Key | Default | Values |
|---|---|---|
| `level` | `info` | `debug`, `info`, `warn`, `error` |
| `format` | `text` | `text`, `json` |

Logs are written to stderr and (with `baremetal run --log-file`, the default) to
`<data_dir>/logs/baremetal.log`, rotated at 10 MiB keeping 3 files. Secrets are redacted.

### `github` (controller and standalone only)

| Key | Default | Notes |
|---|---|---|
| `url` | required | `https://github.com/<owner>/<repo>` = repository scope; `https://github.com/<org>` = organization scope. Only **github.com** is supported. A repository URL never registers organization-wide runners. |
| `runner_group` | `default` | Runner group that owns the scale sets. |
| `auth.type` | `pat` | `pat` or `app`. |
| `auth.token_env` | `BAREMETAL_GITHUB_TOKEN` | Environment variable holding the PAT (wins over the file). |
| `auth.token_file` | `<data_dir>/secrets/github-token` | PAT file; must be mode `0600` on Unix or it is refused. |
| `auth.app.client_id` | - | Required for `type: app`. |
| `auth.app.installation_id` | - | Required for `type: app`. |
| `auth.app.private_key_file` | - | PEM file, mode `0600`. Required for `type: app`. |

With several targets (below), leave `github.url` empty: `github.runner_group` and `github.auth` then become the
defaults that every target inherits.

### `targets[]` - several organizations (or repositories) on the same machines

One controller can serve several GitHub targets with the same pools and the same machines. Every pool registers
**one scale set per target** (same name, so the same `runs-on:` label in every organization), and all of them draw
on the same per-node resource reservations: the fleet is shared, never oversubscribed.

| Key | Default | Notes |
|---|---|---|
| `name` | derived from the URL | Lowercase owner (`org-a`), or `owner-repo` for a repository. Used in `pools[].targets`, in status and in pool IDs (`org-a/linux`). |
| `url` | required | `https://github.com/<org>` or `https://github.com/<owner>/<repo>`; unique. |
| `runner_group` | `github.runner_group` | Runner group in that organization. |
| `auth` | `github.auth` | Leave empty to share the default credentials, for example one classic token with `admin:org` on every organization. Fine-grained tokens and GitHub App installations belong to one organization, so they need their own `auth` block. A `type: pat` block without `token_file`/`token_env` gets its own file, `<data_dir>/secrets/github-token-<name>`. |

```yaml
github:
  auth: { token_file: /var/lib/baremetal/secrets/github-token }   # default credentials
targets:
  - url: https://github.com/org-a                                   # inherits github.auth
  - url: https://github.com/org-b
  - url: https://github.com/org-c
    auth: { token_file: /var/lib/baremetal/secrets/org-c-token }    # fine-grained token for org-c only
pools:
  - name: baremetal-linux          # serves org-a, org-b and org-c
    # ...
  - name: baremetal-macos
    targets: [org-a]               # only org-a gets macOS runners
    # ...
```

**Sharing is fair.** When the organizations want more runners than the fleet can host, free capacity goes one
runner at a time to the organization with the fewest active runners of that pool, and a slot freed by a finished
job goes to an organization that is waiting rather than back to the busiest one. A burst in one organization
cannot starve the others.

`baremetal init --add --github <url>` adds a target to an existing configuration: it converts a single-target file
to this form (keeping a `.bak`), verifies the credentials, registers the scale sets in the new organization and
restarts the service. Converting renames the existing pools from `<pool>` to `<target>/<pool>`; on restart, runners
recorded under the old name are adopted by the renamed pool (matched by scale set name and GitHub URL).

### `controller` / `agent`

| Key | Default | Notes |
|---|---|---|
| `controller.listen` | `127.0.0.1:7443` | Where the controller listens for remote agents. **Loopback by default**; binding a reachable address is an explicit decision. |
| `controller.advertise` | - | Address agents should dial when it differs from `listen`. |
| `controller.local_agent` | `false` | Also run an agent on the controller's machine, so it runs jobs too. Same as `baremetal controller --local-agent`, but also honored by the OS service (which runs `baremetal run`). |
| `agent.controller` | - | `host:port` of the controller. Required in `agent` mode. |

> Distributed mode is described in [architecture.md](architecture.md#distributed-mode); `baremetal nodes invite` and
> `baremetal join` create and consume the credentials, so you normally do not edit `agent:` by hand.

### `node` (this machine's contribution)

| Key | Default | Notes |
|---|---|---|
| `name` | hostname | Shown in `status` and used in pool `nodes:` lists. |
| `labels` | - | Free-form labels matched by pool `node_selector`. |
| `reserve.cpu` | auto | Withheld from runners. Auto: 1 core (a quarter of the cores on hosts with 2 or fewer). |
| `reserve.memory` | auto | Auto: 2 GiB (1 GiB below 8 GiB RAM). |
| `reserve.disk` | auto | Auto: 20 GiB, but at most a fifth of the free disk (at least 1 GiB). `0` means auto, not "none". |
| `max_runners` | `0` | How many runners (jobs) this node accepts at once, across all pools and organizations. `0`: as many as its free resources allow after `reserve`. Each node decides its own concurrency; nothing on the controller caps a pool. |
| `cpu_overcommit` | `0` | `0` or `>= 1`. A value above 1 **explicitly** allows logical CPU overcommit (e.g. `1.5`). Memory and disk are never overcommitted. |
| `work_dir` | `<data_dir>/work` | One directory per runner; wiped after every runner. |

**Each node decides how many jobs it runs.** A pool has no runner ceiling: it takes what its eligible nodes accept,
so adding a machine adds runners without touching the controller, and a machine that should run fewer jobs says so
with its own `node.max_runners` (or a larger `reserve`). Change it in that machine's configuration and restart its
service.

What a node offers = detected CPU/memory minus `reserve`, and free disk minus `reserve.disk`. Free disk is measured
again with every heartbeat (10 s): a volume that fills up while the node runs (other workloads, tool caches that
jobs leave in the account's real home, e.g. `~/Library/Caches` on macOS) shrinks what the node offers, and freeing
space makes it available again without a restart. When a node cannot host a single runner of a pool it could
otherwise serve, the controller logs a warning naming what the pool needs and what the node offers, and logs again
when it has room once more (`baremetal status` then shows little or no free capacity for it).

### `pools[]` - one GitHub runner scale set each

| Key | Default | Notes |
|---|---|---|
| `name` | required | `^[a-z0-9][a-z0-9._-]{0,62}$`; unique. Also the scale set name. |
| `labels` | `[name]` | The first label is shown as `runs-on`. |
| `os` | host OS | `linux`, `darwin`, `windows` |
| `arch` | host arch | `amd64`, `arm64` |
| `executor` | `native` | `native`, `user`, `container`. `sandbox`, `microvm`, `vm` are **reserved and rejected** with an explicit error: Baremetal never silently falls back to another isolation level. |
| `runner.cpu` / `.memory` / `.disk` | required | The hard reservation per runner. All three must be positive; memory at least 256 MiB. |
| `min_idle` | `0` | Idle runners kept warm (`0` = scale to zero), when the nodes accept them. |
| `max_runners` | - | **Deprecated, ignored.** Concurrency is decided by each node (`node.max_runners` and its resources). A file that still sets it loads; `config validate`, `doctor` and the service log say to remove it. |
| `nodes` | any | Restrict placement to these node names. |
| `node_selector` | - | Require these node labels. |
| `image` | executor default | OCI image for `container` pools. |
| `targets` | every target | Names from the top-level `targets` list this pool serves. Only valid with `targets`. |

`baremetal init` proposes conservative values: on macOS one heavy runner owning most of the machine, so a Mac runs
one job at a time; elsewhere 2 CPU / 4 GiB / 20 GiB slices, as many as the machine holds. `init --max-runners N`
sets that machine's `node.max_runners`.

### `runner`

| Key | Default | Notes |
|---|---|---|
| `version` | `latest` | A release tag (`v2.338.2`) or `latest`. The official runner is downloaded from `github.com/actions/runner`, verified against its published SHA-256 and cached per version and platform. Offline, `latest` falls back to the newest cached copy. |
| `cache_dir` | `<data_dir>/cache/runner` | |
| `registration_timeout` | `2m` | A runner that is not up by then is stopped. |
| `stop_grace` | `30s` | Graceful stop window before a forced kill. |
| `idle_grace` | `1m` | How long a runner must be idle before scale-down may remove it. |

### `executors`

| Key | Default | Notes |
|---|---|---|
| `native.home` | per-runner `<work>/<id>/home` | Override `HOME` for runner processes (e.g. share one macOS user home for Xcode). |
| `native.env_passthrough` | - | Host variable names visible to jobs, on top of a minimal safe set (`PATH`, `LANG`, `TZ`, ...). |
| `native.extra_path` | - | Prepended to `PATH` (services start with a minimal `PATH`, e.g. `/opt/homebrew/bin`). |
| `native.caffeinate` | `false` | macOS only: wrap the runner in `caffeinate -i` while it lives. Never changes system sleep settings. |
| `user.account` | - | Existing unprivileged OS account for the `user` executor. `root`/`Administrator` are rejected. |
| `container.runtime` | `auto` | `auto`, `docker`, `podman`. |
| `container.image` | `ghcr.io/actions/actions-runner:latest` | Must match the node's CPU architecture. |
| `container.pull_policy` | `missing` | `missing`, `always`, `never`. |
| `container.pids_limit` | `0` (= 4096) | Processes per container. |
| `container.privileged` | `false` | Explicit opt-in for nested Docker. Never enabled implicitly. |
| `container.mount_docker_socket` | `false` | Explicit opt-in. Gives jobs control of the host Docker daemon (effectively root). |

See [executors.md](executors.md) for what each executor does and does not isolate.

### `security`

| Key | Default | Notes |
|---|---|---|
| `allow_native_on_public_repo` | `false` | Must be `true` to run a non-isolated (`native`/`user`) pool against a **public** repository. Read [SECURITY.md](../SECURITY.md) first. |

### `cache`

| Key | Notes |
|---|---|
| `persistent_paths` | Directories cleanup must never delete (shared toolchains, build caches). Must live **outside** `node.work_dir` (validated). |
| `limits` | Shared caches of this machine kept under a size: a list of `{path, max_size}`. See below. |

Everything a job writes inside its runner directory (workspace, `HOME`, `TMPDIR`) is deleted when the job ends. Caches
your workflows keep elsewhere on purpose, to be reused by the next jobs, are not: they grow until the disk is full.
`cache.limits` bounds them without wiping them:

```yaml
cache:
  limits:
    - path: /Users/ci/Library/Caches/ci/bazel-disk-cache        # bazel --disk_cache
      max_size: 40GiB
    - path: /Users/ci/Library/Caches/ci/bazel-repository-cache/content_addressable  # bazel --repository_cache
      max_size: 10GiB
```

**Point it only at caches whose files are independent.** Trimming deletes files one by one, which is safe only where
each file is a separate entry that the tool fetches or rebuilds when it is missing: Bazel's `--disk_cache`, the
`content_addressable` directory of Bazel's `--repository_cache` (downloaded archives), `ccache`, `sccache`, Go's build
cache (`GOCACHE`).

It is **not** safe for a build tool's working tree, where files depend on each other: a Bazel output base
(`--output_base`, `--output_user_root`), the `contents` directory of Bazel's `--repository_cache` (extracted
repositories that output bases link to; limit `content_addressable` instead, never the whole repository cache), a
Cargo `target` directory, Xcode's `DerivedData`, the Go module cache
(`GOMODCACHE`), or a directory of downloaded tools. The tool keeps believing that the sources it fetched or the
outputs it built are present, and the next builds fail ("couldn't find file", a tool that looks installed but is
missing) until the whole tree is wiped. Bound those with the tool itself (`bazel clean --expunge`, `cargo clean`), or
remove the whole directory while no job runs.

Baremetal recognizes two of them: a Bazel output base (it holds a `DO_NOT_BUILD_HERE` file) and a Cargo target
directory (`.rustc_info.json`). `config validate` refuses one as a limit's `path`, and when one sits inside a limited
directory, the agent leaves it whole, does not count it toward `max_size`, and logs a warning once.

The agent measures each directory when it starts, after every job and every 15 minutes. Over `max_size`, it deletes
the files used least recently (access or modification time, whichever is later) until the directory is back to 90% of
`max_size`. The cache stays warm: what recent builds use is kept.

* With no job running on the machine, any file may go; a runner starting meanwhile interrupts the trim.
* While jobs run, files used in the last hour are kept (a build may be about to read them), so a busy cache can stay
  over its limit until the machine is idle. The log says so.
* Only files are deleted, never directories, and symbolic links are deleted without following them.
* The path must be a dedicated cache directory: trimming deletes its files. It must be absolute, and must neither be a
  file system root, contain your home directory, nor contain or sit inside `data_dir`, `node.work_dir` or
  `runner.cache_dir`, nor be a Bazel output base or a Cargo target directory (validated).
* The setting belongs to the machine: on a fleet, put it in the configuration of the node that holds the cache.

### `observability`

| Key | Notes |
|---|---|
| `metrics_listen` | `host:port` for an optional Prometheus endpoint (e.g. `127.0.0.1:9477`). Off when empty. |

## Environment overrides

Applied after the file is loaded (non-empty values only):

| Variable | Overrides |
|---|---|
| `BAREMETAL_CONFIG` | config file path |
| `BAREMETAL_MODE` | `mode` |
| `BAREMETAL_DATA_DIR` | `data_dir` (also the default location of the config file) |
| `BAREMETAL_LOG_LEVEL` / `BAREMETAL_LOG_FORMAT` | `log.level` / `log.format` |
| `BAREMETAL_GITHUB_URL` | `github.url` |
| `BAREMETAL_CONTROLLER_LISTEN` | `controller.listen` |
| `BAREMETAL_CONTROLLER` | `agent.controller` |
| `BAREMETAL_NODE_NAME` | `node.name` |
| `BAREMETAL_GITHUB_TOKEN` (name configurable with `auth.token_env`) | the PAT |

CLI flags win over environment variables (`--config`, `run --mode`, ...).

## Validation rules (summary)

* `mode`, `log.*`, `github.auth.type`, `executors.container.runtime` must be one of their listed values.
* `github.url` must be a valid github.com repository or organization URL; with `targets`, it must be empty and
  every target needs a valid, unique URL and name, complete credentials, and at least one pool serving it.
* `pools[].targets` must name existing targets.
* At least one pool (outside agent mode); unique, well-formed names.
* `os`/`arch`/`executor` known; `container` only on `linux` pools; `user` not on Windows; reserved executors rejected.
* Positive per-runner resources; `min_idle >= 0`. A `pools[].max_runners` is not an error: it is reported as
  deprecated and ignored.
* `node.cpu_overcommit` is `0` or `>= 1`; reserves and caps not negative.
* `controller.listen`, `observability.metrics_listen` must be `host:port`.
* `cache.persistent_paths` must not be inside `node.work_dir`.
* `cache.limits[]`: an absolute, dedicated cache directory listed once, with a positive `max_size`; not a Bazel output
  base or a Cargo target directory.
* `executors.user.account` required (and unprivileged) when a pool uses the `user` executor.

## Versioning and migration

The file carries a schema `version` (currently `1`; omitted means current). On load:

1. a version **newer** than the binary understands is refused with "upgrade baremetal";
2. an **older** version is migrated step by step on the generic YAML tree (one migration
   function per version bump, see `internal/config/load.go`) *before* strict decoding;
3. the result is validated.

There is only schema `1` so far, so no migration exists yet. The policy for future
changes: additive, optional keys do not bump the version; renamed, removed or
re-typed keys bump it and ship a migration plus a CHANGELOG entry. Migrations run in
memory; Baremetal never rewrites your file without being asked (`baremetal init`
writes it, and refuses to replace an existing one without `--force`).
The SQLite database has its own schema version (`PRAGMA user_version`) with embedded,
append-only migrations; a database from a newer binary is refused rather than corrupted.

## Full example (the three-machine fleet)

See [quickstart.md](quickstart.md#example-fleet-mac-mini-linux-and-windows).
