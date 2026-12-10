# Installation

## What gets installed, exactly

Installing Baremetal is deliberately boring. **Nothing is modified outside the paths
listed here**, nothing runs as root/administrator unless you ask for a system service, and
the installers never edit shell profiles or the machine `PATH`.

### 1. The binary (installers)

| Script | Downloads | Verifies | Writes |
|---|---|---|---|
| `install.sh` (Linux, macOS) | `baremetal_<version>_<os>_<arch>.tar.gz` and `checksums.txt` from the GitHub release | SHA-256 of the archive against `checksums.txt`; **aborts on mismatch or missing entry** | `~/.local/bin/baremetal` (or `--bin-dir DIR`; `--system` = `/usr/local/bin`, using `sudo` only if that directory is not writable, after telling you) |
| `install.ps1` (Windows) | `baremetal_<version>_windows_<arch>.zip` and `checksums.txt` | same | `%LOCALAPPDATA%\Baremetal\bin\baremetal.exe` (or `-BinDir`); user `PATH` only with `-AddToPath` |

Both scripts: pick the OS/arch automatically, resolve `latest` through the GitHub API or use
`--version`/`-Version`, work in a temporary directory that is removed afterwards, run the
downloaded binary once (`version`) before replacing anything, keep an existing binary as
`baremetal.previous`, install atomically, refuse to overwrite something that is not a
Baremetal binary, and support `--dry-run`/`-DryRun`. They never start a service.

```sh
install.sh --dry-run                                  # show what would happen
install.sh --version v0.1.0 --bin-dir ~/bin
install.sh -- init --github https://github.com/OWNER/REPO       # install, then run init
install.sh -- join --controller HOST:PORT --token TOKEN         # install, then join a fleet
curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- init --github https://github.com/OWNER/REPO
```

```powershell
& ([scriptblock]::Create((irm https://baremetal.tools/install.ps1))) -DryRun
& ([scriptblock]::Create((irm https://baremetal.tools/install.ps1))) -Version v0.1.0 -Run init,--github,https://github.com/OWNER/REPO
```

> Releases are **not code-signed or notarized**. The only integrity guarantee is the SHA-256
> checksum published over HTTPS with the release (plus an SBOM per archive). On macOS the
> binary downloaded with `curl` carries no quarantine flag; if you download it with a
> browser, Gatekeeper will block it until you clear the flag (`xattr -d com.apple.quarantine`)
> - do that only after verifying the checksum yourself.

### Manual install (fallback; works before `baremetal.tools` is connected)

1. Open <https://github.com/euskadi31/baremetal/releases> and download the archive for your OS/arch
   plus `checksums.txt`.
2. Verify: `sha256sum --check --ignore-missing checksums.txt` (Windows:
   `Get-FileHash -Algorithm SHA256 file.zip`, compare by eye with `checksums.txt`).
3. Extract and put `baremetal` (or `baremetal.exe`) somewhere on your `PATH`.

The installer scripts are served from the website only after DNS is configured (see
`website/README.md`); until then use `scripts/install.sh` / `scripts/install.ps1` from the
repository, or the manual route above.

### 2. Configuration and state (`baremetal init`)

`init` creates the data directory (see [configuration.md](configuration.md#where-the-file-lives)) containing
`config.yaml`, the secrets directory (mode `0700`, token file `0600`), `state.db`, `logs/`,
`work/` (per-runner directories, wiped after each runner), `cache/runner/` (verified runner
distributions, one per version/platform) and `diagnostics/`.

### 3. The OS service (`baremetal service install`, or `init`)

`baremetal init` installs a service unless you pass `--no-service`; `baremetal service
install|start|stop|restart|status|uninstall` manages it afterwards. Add `--dry-run` to see
every file and command first. Elevation is never automatic: when root/Administrator is needed
the command says why and stops.

| OS | Default (non-root user) | Machine-wide | Files / objects created |
|---|---|---|---|
| Linux | `systemd --user` unit (+ `loginctl enable-linger` so it survives logout/boot) | `--system`: system unit running as the unprivileged `baremetal` account (created if missing) | `~/.config/systemd/user/baremetal.service` or `/etc/systemd/system/baremetal.service`; the `baremetal` account and its data directory |
| macOS | **LaunchAgent** in your login session (needed for Xcode, Simulator, login keychain); starts at login, so enable automatic login for a headless Mac | `--daemon`: LaunchDaemon, starts at boot without a session (install with `sudo ... --daemon --run-as <user> --config <that user's config>`; cannot run every Xcode workload) | `~/Library/LaunchAgents/tools.baremetal.baremetal.plist` or `/Library/LaunchDaemons/tools.baremetal.baremetal.plist` |
| Windows | Windows service via the Service Control Manager (needs an elevated prompt) | - | service `baremetal`, running as the unprivileged virtual account `NT SERVICE\baremetal` |

Every service: starts automatically (boot for system scopes, login for user scopes), stops
gracefully (jobs get `runner.stop_grace` before a forced kill), restarts after failure, and logs
to `<data dir>/logs/baremetal.log` (rotated) as well as the platform journal. **Services never
run jobs as root/administrator by default.**

Platform caveats are in [executors.md](executors.md) (macOS GUI session, Windows has no
interactive desktop in a service).

### Joining a machine to an existing fleet

```sh
# on the machine set up with `init` (the controller)
baremetal nodes invite --name-hint my-linux-box

# on the new machine: the one line printed by invite (no GitHub credentials needed)
curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- join --token <token>
```

`invite` prints a single-use token inside a ready-to-paste line. The first time, on a machine set up by `init`, it
asks to turn that machine into the fleet's controller: it then also listens for agents (port 7443 on every
interface, so only on a trusted network; `--address <host>` sets the address agents dial when the detected one is
wrong), keeps running jobs itself, and its service is restarted.

`join` enrolls the machine, then installs and starts the OS service, like `init` (`--no-service` to skip it;
`--controller HOST:PORT` overrides the address in the token). On Windows run it from an elevated PowerShell; if
the rights are missing, `join` stops **before** using the token.

On macOS the service is a LaunchAgent: it runs in the user's login session, which Xcode, XCTest and the Simulator
need. To have it start at boot, turn on automatic login for that user (System Settings > Users & Groups). A
LaunchDaemon (`--daemon`) starts without a login but its jobs cannot run XCTest
(`com.apple.testmanagerd.control ... lookup error 3`), the Simulator or the login keychain.

> Distributed mode is covered by automated tests on a single machine; two physical machines are unverified
> (see [testing.md](testing.md)).

### Upgrading

Re-run the installer (or replace the binary), then `baremetal service restart`. The previous
binary stays as `baremetal.previous`. **Drain first** if jobs are running: restarting an
*agent* process does not re-adopt in-flight runners (they are killed and cleaned up).

```sh
baremetal nodes drain <node>        # stop placing new runners; running jobs finish
baremetal runners list              # wait until it is empty
baremetal service restart
baremetal nodes drain <node> --undo
```

Configuration is kept; schema migrations are applied in memory at load
([configuration.md](configuration.md#versioning-and-migration)); the database migrates itself.

### Uninstalling

```sh
baremetal uninstall --dry-run                  # preview
baremetal uninstall                            # stop and remove the OS service
baremetal uninstall --purge-data               # also delete Baremetal's own files in the data directory
baremetal uninstall --delete-scale-sets        # also delete the runner scale sets it created on GitHub
```

Only Baremetal-owned resources are touched. It refuses unsafe data locations (`/`, your home
directory, system directories, directories that do not look like a Baremetal data directory).
It never removes the installed binary, the Linux `baremetal` service account, or anything on
GitHub that is not a scale set. Delete the binary yourself.
