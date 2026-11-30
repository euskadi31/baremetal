# Instructions for coding agents

## Before every push: run the gates

**Never push (to any branch, and never create or move a tag) until `scripts/gates.sh` passes locally.**

```sh
scripts/gates.sh        # or: make gates
```

It runs, locally, every gate CI enforces (`ci.yml`) and the platform tests (`platform.yml`) can reproduce here:
gofmt, `go mod tidy`/`verify`, `go vet` (with the `realgithub` and `docker` tags, and for Windows),
golangci-lint for linux, darwin **and windows**, the license notices, govulncheck, cross-compilation, shellcheck,
the race test suite and the installer tests on this host, and in Docker: the Linux race suite as a non-root user
(as CI), the coverage thresholds, the root-only tests, `install.sh` under **dash**, a parse of the PowerShell
scripts, and a repetition (`GATES_STRESS`, default 3) of the timing-sensitive packages to catch flaky tests.

* Passing on macOS alone proves nothing for Linux or Windows: do not skip the Docker part (`GATES_NO_DOCKER` is
  for quick local iterations only, never before a push).
* Windows runtime tests (`go test` on Windows, `scripts/test-install.ps1`) can only run in CI. After a push that
  touches Windows code or `install.ps1`, dispatch `platform.yml` (`gh workflow run platform.yml --ref <branch>`)
  and wait for it before tagging.
* A release tag is pushed only on a commit whose CI and platform runs are green.
* A test that fails intermittently is a bug to understand (race, ordering, timing assumption), not something to
  re-run until green.
