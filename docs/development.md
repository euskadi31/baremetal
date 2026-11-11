# Development

Everything needed to build and test runs locally with **no credentials and no network**
(except the Go module proxy and, for some tooling, `go install`).

## Prerequisites

* Go 1.27.3 or newer (the version is pinned in `go.mod` and CI; the official scale set SDK
  requires it)
* `make` (optional; every target is a plain command), `bash`, `python3` (installer tests)
* Optional tools: `golangci-lint` v2 (built with a Go at least as new as `go.mod`'s language
  version - install it with the same toolchain: `go install
  github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0`), `govulncheck`
  (`go install golang.org/x/vuln/cmd/govulncheck@v1.9.0`), `shellcheck`, `actionlint`,
  `goreleaser`, Docker (container executor integration test)

## Everyday commands

```sh
make build        # ./bin/baremetal (CGO disabled, version injected)
make test         # go test ./...
make race         # go test -race ./...
make e2e          # end-to-end tests against the local fake GitHub service
make lint         # golangci-lint run ./... (config: .golangci.yml)
make vet fmt-check
make cover        # tests + coverage thresholds (scripts/coverage.sh)
make vuln         # govulncheck ./...
make cross        # compile all six release targets
make shell-test   # installer script tests
```

## Layout

See [architecture.md](architecture.md#packages). Tests live next to the code; `test/e2e`
runs the real controller, scheduler, agent, native executor and the official SDK against
`test/fakegithub` (an in-memory fake of the scale set service); `internal/testutil` builds a
fake `Runner.Listener` binary used by process lifecycle tests; `test/realgithub` is the opt-in
real-GitHub suite (build tag `realgithub`).

## Conventions

* Idiomatic Go, small consumer-owned interfaces, constructor injection, no global mutable
  state, `log/slog`, `context` propagation, wrapped errors with `errors.Is/As`.
* Standard library first; every new runtime dependency needs a license audit
  (`scripts/gen-notices.sh` lists linked modules and their licenses; MIT, BSD and Apache-2.0 are accepted).
* OS-specific code in `_unix.go`/`_windows.go`/`_darwin.go` files with `go:build` tags; no
  Unix-only code in shared packages. Verify with `make cross`.
* No `time.Sleep` synchronization in tests; no real network in unit tests; fake clocks where
  time matters.
* Commands launch subprocesses with argument arrays, never shell strings. Destructive file
  operations are confined to Baremetal-owned directories.
* Never log or print secrets; they go through the redactor.
* Do not weaken auth, validation, isolation or cleanup restrictions to make something pass.

## Regenerating protobuf code

`proto/` holds the controller-agent contract; generated Go is checked in. See
`scripts/gen-proto.sh` for the tool versions it expects.

## Dependency and Actions update policy

* Dependabot (`.github/dependabot.yml`) proposes weekly grouped updates for Go modules and
  GitHub Actions. A human reviews and merges.
* Every action is pinned by full commit SHA with the version in a trailing comment
  (`uses: owner/repo@<sha> # v1.2.3`); Dependabot updates both. Look up SHAs with
  `gh api repos/OWNER/REPO/commits/<tag> --jq .sha`; never copy an action version from memory.
* The Go version and tool versions used in CI (`GOLANGCI_LINT_VERSION`, `GOVULNCHECK_VERSION`
  in `ci.yml`) are bumped deliberately in PRs.
* The scale set SDK (`github.com/actions/scaleset`) is a **public preview**: pin an exact
  tagged version, read its release notes, and run `make e2e` plus the real-GitHub suite before
  bumping. Only `internal/github` may import it.

## CI

* `ci.yml` (every PR; hosted runners only; no secrets): module verification, tidy check, gofmt,
  vet, golangci-lint, unit tests, race detector, e2e, coverage thresholds, govulncheck,
  six-target cross-compilation, installer script tests and the notices check.
* `platform.yml`: native test jobs on Linux amd64/arm64 and Windows for every PR; **macOS runs on
  a schedule, manual dispatch and releases** (hosted macOS is expensive). All jobs default to
  GitHub-hosted runners so the project can validate itself even if a Baremetal fleet is broken;
  dispatch it with `use_self_hosted: true` to run the Linux job on your own `baremetal-linux`
  scale set once it is stable.
* `release.yml` (tag `v*`): gates on both workflows, then GoReleaser. `pages.yml` publishes the website.

## Cutting a release

1. Update `CHANGELOG.md`; make sure `scripts/gen-notices.sh --check` passes.
2. `git tag -s v0.x.y && git push origin v0.x.y` (releases stay in the `v0.x.y` range until the
   cross-platform and real-GitHub validation in [testing.md](testing.md) is complete).
3. Dry-run locally: `goreleaser release --snapshot --clean --skip=publish,sbom`.

Nothing is signed or notarized, and no reproducibility claim is made.
