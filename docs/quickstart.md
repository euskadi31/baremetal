# Quick start

Goal: one machine of yours runs your GitHub Actions jobs, several at a time, with no
Kubernetes and no YAML editing.

> Baremetal is **v0.x**. The end-to-end test suite runs against a *fake* GitHub service;
> behaviour against real GitHub is verified only by the opt-in procedure in
> [testing.md](testing.md). Start with a **private test repository**.

## 1. Install the binary

```sh
# Linux / macOS (installs to ~/.local/bin; verifies the SHA-256 checksum)
curl -fsSL https://baremetal.tools/install.sh | sh

# Windows (PowerShell)
irm https://baremetal.tools/install.ps1 | iex
```

Until `baremetal.tools` is connected, use the same scripts from the repository or
download an archive from [GitHub Releases](https://github.com/euskadi31/baremetal/releases)
and verify it against `checksums.txt` - see [installation.md](installation.md).

## 2. Create a token

A fine-grained personal access token limited to your test repository with **Administration:
read and write** (details and alternatives: [github-authentication.md](github-authentication.md)).

## 3. Initialize

```sh
baremetal init --github https://github.com/YOU/YOUR-REPO
```

`init` detects the machine, verifies your credential, creates (or reuses) the scale set,
downloads and checksum-verifies the official runner, writes the configuration, installs an
OS service, starts it, waits for the GitHub connection and prints the exact `runs-on`
value, for example:

```
runs-on: baremetal-linux
```

It is idempotent: running it again never duplicates scale sets, services or runners.
Preview without changing anything: `baremetal init ... --dry-run`.
Don't want a service yet? `--no-service`, then run `baremetal run` in a terminal.

## 4. Point a workflow at it

```yaml
# .github/workflows/hello.yml
name: hello
on: workflow_dispatch
jobs:
  hello:
    runs-on: baremetal-linux      # the value init printed
    steps:
      - uses: actions/checkout@v4
      - run: uname -a && echo "hello from my own machine"
```

Trigger it (`gh workflow run hello.yml`) and watch:

```sh
baremetal status
```

You should see the pool, GitHub `connected`, a runner starting, becoming running, and then
disappearing when the job ends (each runner serves exactly one job). Several jobs queued
at once run concurrently, up to what the machine accepts (its free resources, and its `node.max_runners` if set);
extra jobs simply wait in GitHub's queue.

Other useful commands: `baremetal runners list [--all]`, `baremetal pools list`,
`baremetal logs [runner-id]`, `baremetal doctor`.

## Example fleet: Mac mini, Linux and Windows

Three machines, three scale sets, one controller:

| Machine | OS | Pool (scale set) | Executor | Concurrency |
|---|---|---|---|---|
| Mac mini (16 GB RAM, 256 GB SSD) | macOS arm64 | `baremetal-macos` | `native`, launch agent in the user session | **1** heavy (Xcode) runner |
| HP ProDesk | Linux amd64 | `baremetal-linux` | `container` if Docker/Podman exists, else `native` | a few small runners |
| HP ProDesk | Windows amd64 | `baremetal-windows` | `native` | a few small runners |

Use **one homogeneous platform per scale set**. Selecting them from workflows:

```yaml
jobs:
  build-linux:
    runs-on: baremetal-linux
    steps: [{ uses: actions/checkout@v4 }, { run: make test }]
  build-windows:
    runs-on: baremetal-windows
    steps: [{ uses: actions/checkout@v4 }, { run: go test ./... }]
  build-ios:
    runs-on: baremetal-macos
    steps:
      - uses: actions/checkout@v4
      - run: xcodebuild -scheme App -destination 'platform=iOS Simulator,name=iPhone 16' test
```

A controller configuration matching this fleet (Mac mini as controller *and* node; the
two ProDesks as remote agents). Pool resources are per-runner **hard reservations**:

```yaml
version: 1
mode: controller
github:
  url: https://github.com/YOU/YOUR-REPO
controller:
  listen: 0.0.0.0:7443            # reachable by the other machines. Only on a trusted network.
pools:
  - name: baremetal-macos
    os: darwin
    arch: arm64
    executor: native
    runner: { cpu: "8", memory: 10GiB, disk: 60GiB }
  - name: baremetal-linux
    os: linux
    arch: amd64
    executor: container
    runner: { cpu: "2", memory: 4GiB, disk: 20GiB }
  - name: baremetal-windows
    os: windows
    arch: amd64
    executor: native
    runner: { cpu: "2", memory: 4GiB, disk: 20GiB }
node:
  max_runners: 1               # this Mac runs one job at a time (it shares one HOME below)
executors:
  native:
    home: /Users/ci            # macOS: Xcode, keychain and simulators want the real home (safe with one job at a time)
    caffeinate: true
```

Pools have no runner ceiling: **each machine decides how many jobs it runs**, from its free resources and its own
`node.max_runners`. A ProDesk with 8 cores takes three 2-CPU Linux runners after its reserve; to make one take fewer,
set `node.max_runners` in that ProDesk's configuration.

On the Mac mini run `baremetal controller --local-agent` (the controller plus an agent on the same machine).
The `executors:` and `node:` settings apply to the machine whose configuration file they are in, so each agent
keeps its own (for example `caffeinate` only matters on the Mac).

Join the ProDesks (agents need **no** GitHub credentials and **no** inbound ports):

```sh
# on the controller
baremetal nodes invite --name-hint prodesk-linux       # prints the line to run (one-time token, default 1h)

# on the Linux ProDesk: that line installs, enrolls, and starts the service
curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- join --token <token>
```

> Distributed mode is covered by automated tests that run a controller and several agents on one machine over
> real mutual-TLS gRPC. Two **physical** machines over a real network are **unverified** until you run scenario 8 in
> [testing.md](testing.md).

## Several organizations on the same machines

One fleet can run the CI of several GitHub organizations. Each pool registers a scale set in every organization
(same name, so the same `runs-on:` everywhere) and the machines' capacity is shared fairly between them. See
[`targets`](configuration.md#targets---several-organizations-or-repositories-on-the-same-machines).

Example: an HP ProDesk (Linux) as controller and node, plus a Mac mini as a second node, serving `org-a`, `org-b`
and `org-c`.

**1. On the ProDesk, set up the first organization, then add the others:**

```sh
curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- init --github https://github.com/org-a
baremetal init --add --github https://github.com/org-b                           # reuses the token if it can manage org-b
baremetal init --add --github https://github.com/org-c --token-file ~/org-c-token  # or a token of its own
```

A classic token with `admin:org` on every organization is enough on its own; fine-grained tokens are per
organization (see [github-authentication.md](github-authentication.md#several-organizations)).

**2. Add a macOS pool** to the ProDesk's `config.yaml` (the ProDesk becomes the controller in step 3):

```yaml
targets:                      # written by init --add
  - { name: org-a, url: https://github.com/org-a }
  - { name: org-b, url: https://github.com/org-b }
  - { name: org-c, url: https://github.com/org-c, auth: { token_file: /home/ci/org-c-token } }
pools:
  - name: baremetal-linux     # written by init: runs on the ProDesk, for every organization
    # ...
  - name: baremetal-macos     # runs on the Mac mini, for every organization (add `targets: [org-a]` to restrict)
    os: darwin
    arch: arm64
    executor: native
    runner: { cpu: "8", memory: 10GiB, disk: 60GiB }
```

Then `baremetal config validate && baremetal service restart`.

**3. Join the Mac mini** (no GitHub credentials, no inbound port):

```sh
# on the ProDesk: the first invite turns it into the controller (it keeps running jobs) and prints the line to run
baremetal nodes invite --name-hint mac-mini

# on the Mac mini, logged in as the user that runs the jobs: installs, enrolls, starts the service
curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- join --token <token>
```

On the Mac, turn on automatic login for that user so Baremetal starts at boot in its session (Xcode and XCTest need
it).

`baremetal status` lists one line per pool and organization (`org-a/baremetal-linux`, ...). Workflows in any of
the organizations use `runs-on: baremetal-linux` or `runs-on: baremetal-macos`.

> Several organizations are covered by automated tests (a controller serving two fake GitHub organizations with the
> real scale set SDK, shared capacity, fairness, deregistration from the right organization). Real GitHub
> organizations are **unverified**.

## Next

* [installation.md](installation.md) - services, what the installers change, uninstall
* [configuration.md](configuration.md) - every setting
* [executors.md](executors.md) - what each executor isolates (and does not)
* [SECURITY.md](../SECURITY.md) - **read before using public repositories**
* [troubleshooting.md](troubleshooting.md)
