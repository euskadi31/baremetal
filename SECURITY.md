# Security

Baremetal **executes arbitrary CI workload code on physical machines you own**. Treat it as
privileged infrastructure even for a personal installation. This document states what it
protects, what it does not, and how to use it safely.

## Supported versions

| Version | Supported |
|---|---|
| latest `v0.x` release | yes (best effort) |
| older `v0.x` releases | no: upgrade |

Baremetal is pre-1.0 software. There is no long-term-support branch.

## Reporting a vulnerability

**No private vulnerability reporting channel is configured for this project yet, and no
security contact address is published.** Please do not invent or guess one.

* Preferred, once enabled by the maintainer: GitHub's *Report a vulnerability* button under the
  repository's **Security** tab (private vulnerability reporting). The maintainer is encouraged to
  enable it (Settings → Code security → Private vulnerability reporting).
* Until then: open an issue that says only that you have a security problem **without any
  technical detail, exploit or secret**, and ask for a private channel; the maintainer will reply
  there. Never post tokens, JIT configurations, private keys or enrollment tokens in an issue.

There is no bug bounty and no response-time guarantee.

## Threat model

### What Baremetal is designed to protect

* **GitHub credentials** never reach job environments or remote agents. The controller owns them;
  nodes receive only a short-lived, single-use JIT runner configuration for one runner.
* **Runner registrations** are ephemeral: one job per registration, never reused.
* **The controller ↔ agent channel** (distributed mode) is mutually authenticated; the controller can
  only request well-defined lifecycle operations (start/stop a runner). There is **no remote shell or
  arbitrary command execution**.
* **The host filesystem outside Baremetal's directories** is protected from Baremetal's own cleanup:
  destructive operations are confined to paths strictly inside the configured work directory.
* **Secrets in logs**: logs, errors and preserved diagnostics are redacted (known tokens, token-shaped
  strings, PEM keys, JWTs, long base64 blobs such as JIT configs).
* **Downloads**: the official runner is fetched only from `github.com/actions/runner` release URLs, its
  SHA-256 is verified against the published value before extraction, and archive extraction rejects path
  traversal, absolute paths, hard links, devices and escaping symlinks.

### What Baremetal does **not** protect against

* **A malicious workflow on a non-isolated executor.** Code in a job runs with the privileges of the
  account that runs the runner. Baremetal cannot stop it from reading files, reaching your LAN, attacking
  other jobs on the same machine, or persisting changes (see isolation below).
* A compromised host kernel or container runtime.
* A malicious or compromised GitHub account/repository owner who controls the workflows.
* Anyone who can read the controller's data directory (it holds the GitHub credential reference, the
  controller database and, in distributed mode, the certificate authority key). Protect it with OS
  permissions.
* Network attackers on a controller endpoint that you chose to expose beyond loopback without additional
  controls (see network exposure).
* Supply-chain compromise of dependencies or of GitHub's runner release (mitigated, not eliminated, by
  checksums and an audited dependency list). **Releases are not code-signed or notarized.**

## Trust boundaries

```
 GitHub  ──(HTTPS, PAT/App token)──►  controller ──(mTLS gRPC, lifecycle commands only)──►  agent
                                          │                                                  │
                                    SQLite state,                                      runner process
                                  CA key (distributed)                            (JIT config only, one job)
```

1. **GitHub ↔ controller**: authenticated with your PAT or GitHub App; the only place long-lived GitHub
   credentials exist.
2. **Controller ↔ agent**: the agent initiates the connection; each agent has its own certificate; enrollment
   uses one-time, expiring, revocable tokens (only a hash is stored). An agent never executes commands from an
   unauthenticated controller.
3. **Agent ↔ job**: *the weakest boundary* and the one you choose with the executor. See below.

## Isolation: executors are not equal

| Executor | What it gives you | What it does not |
|---|---|---|
| `native` | per-runner directories, HOME/TMP, process-tree cleanup | **no security boundary at all**; jobs are the agent's user |
| `user` | file permissions between an unprivileged account and the agent (agent runs as root to switch) | shared kernel, network, process table, same account for all runners; **not a sandbox** |
| `container` (Linux) | unprivileged, all capabilities dropped, no-new-privileges, resource/pid limits, separate filesystem, no Docker socket by default | shared host kernel; **not a VM**; opt-ins `privileged`/`mount_docker_socket` remove most of the protection |
| VM / microVM / sandbox | would be a real boundary | **not implemented in V1**; configuration rejects these names |

**Process-level separation is not equivalent to a secure sandbox.** "Ephemeral runner" means ephemeral
*registration*, not an ephemeral machine: a job can leave persistent changes outside the work directory.

## Public repositories

Do not run workflows from **public repositories** on native or user runners. Anyone who can open a pull
request (including from a fork) may be able to execute code on your machine with access to your LAN
services and any file the runner's account can read.

Baremetal's safeguards: `baremetal init` requires an explicit acknowledgment before attaching a `native`/`user`
pool to a public repository, and the controller refuses to start such a configuration unless
`security.allow_native_on_public_repo: true`. With GitHub App auth the visibility cannot be queried and a
warning is logged instead. For **organization scope** no per-repository check is possible: restrict the runner
group's repository access.

Recommended GitHub settings if you must serve a public repository (none of which makes native mode safe):

* Settings → Actions → General → **Fork pull request workflows**: *Require approval for all outside collaborators*
  (or all contributors).
* Restrict which workflows and actions may run; never use `pull_request_target` with untrusted checkouts.
* Give workflows the minimum `GITHUB_TOKEN` permissions; keep secrets out of fork-triggered workflows.
* Prefer **GitHub-hosted runners** for untrusted PRs and keep Baremetal runners for trusted branches/environments.
* Put runners on an isolated network segment with no access to personal LAN services; use a dedicated
  low-privilege account; use `container` at minimum.

## Credential handling

* Credentials are referenced from the configuration by **file path or environment variable name**, never stored
  in YAML. Files are created `0600` in `0700` directories; group/other-readable secret files are refused on Unix.
* Prefer a **fine-grained PAT limited to the target repository** or a **GitHub App** installed only where needed
  ([docs/github-authentication.md](docs/github-authentication.md)).
* A JIT configuration is a credential for one runner registration. It is passed to the runner through the process
  environment (never argv), redacted from output, and discarded with the runner. With the container executor it is
  also visible to anyone with access to the Docker daemon.
* Enrollment tokens: expire (default 1 hour, max 7 days), single-use, revocable, shown once, stored hashed. Treat them
  like passwords until used.
* Agent identity (distributed mode): a per-agent client certificate under the agent's data directory with owner-only
  permissions; no GitHub credentials are stored on agents.

## Network exposure

* The controller's agent endpoint binds to **loopback by default** (`127.0.0.1:7443`). Remote agents require you to
  set `controller.listen` to a reachable address, which `baremetal doctor` flags. Do not expose it to the public
  internet; use a trusted network or an authenticated tunnel/VPN, and a firewall.
* Agents need **no inbound port**: they dial out.
* The optional Prometheus endpoint (`observability.metrics_listen`) is unauthenticated: keep it on loopback or a
  protected network.

## Platform-specific risks

* **Linux**: the `user` executor needs a root agent; `container` with Docker means the Docker daemon (root) is part of
  your trusted base; mounting the Docker socket is equivalent to root on the host.
* **macOS**: GUI/Xcode workloads need a user-session launch agent, so jobs run as that interactive user with access to
  its keychain and files; a launch daemon cannot run all Xcode workloads. `HOME` sharing (`native.home`) trades
  isolation for compatibility. No Seatbelt/`sandbox-exec` isolation is provided or claimed.
* **Windows**: services run as an unprivileged virtual account by default (never Administrator); a Windows service has
  no interactive desktop; Job Objects supervise process trees but are not a security boundary; there is a short window
  between process creation and Job Object assignment.

## Operational recommendations

* Run runners as a **dedicated unprivileged account**; never as root/administrator.
* Keep the data directory private; back up nothing from it that you would not store as a secret.
* Drain nodes before maintenance; keep Baremetal and the runner up to date (`runner.version: latest` is verified
  and cached; pin a tag for reproducibility).
* Review `baremetal doctor` output after setup and after network changes.
