# Contributing

Thanks for helping. Baremetal is a small, security-sensitive infrastructure tool, so changes are held to a
"minimal, reviewable, tested" standard.

## Ground rules

* **Open an issue first** for anything bigger than a small fix, so we agree on the approach.
* Keep PRs small and focused; one logical change each. Preserve existing conventions; do not refactor unrelated code.
* **Behaviour changes need tests** (error paths, recovery and concurrency included). The core suite runs locally with
  no credentials: see below.
* Do not weaken authentication, validation, isolation, cryptography or the cleanup-path restrictions.
* No secrets in code, tests, fixtures, logs or docs.
* Be accurate in docs: describe only what exists; mark anything unverified as unverified (see
  [docs/testing.md](docs/testing.md)).

## Running the checks locally

```sh
go test ./...                 # unit + local integration tests (no network, no credentials)
go test -race ./...           # race detector
go test -race ./test/e2e/...  # end-to-end against the local fake GitHub service
golangci-lint run ./...       # golangci-lint v2, config in .golangci.yml
go vet ./... && gofmt -l .
./scripts/coverage.sh         # coverage thresholds
```

`make help` lists the same targets. Details and tool versions: [docs/development.md](docs/development.md).
Platform-specific code needs testing on the real OS when you touch it: say in the PR which platforms you validated
(cross-compilation proves it builds, not that it works).

## Commit messages and PRs

[Conventional Commits](https://www.conventionalcommits.org/): `feat:`, `fix:`, `docs:`, `test:`, `refactor:`, `chore:`,
`ci:`, optionally with a scope (`feat(scheduler): ...`), `!` or a `BREAKING CHANGE:` footer for breaking changes.
Write in English. The PR template asks for description, related issue, tests, platform validation and breaking changes.

## Project conventions

* Go, idiomatic: small consumer-owned interfaces, constructor injection, no global mutable state, `log/slog`,
  `context` propagation, wrapped errors (`errors.Is/As`), bounded goroutines, explicit shutdown.
* Standard library first. A new runtime dependency needs justification and a license audit (MIT-compatible).
* OS-specific code in tagged files; shared packages stay portable.
* Subprocesses use argument arrays, never shell strings. File deletion stays inside Baremetal-owned directories.
* Tests: table-driven, deterministic clocks, no `time.Sleep` synchronization, no real network, no root unless tagged.
* Only `internal/github` may import the official scale set SDK.

## Dependency updates

Dependabot proposes weekly Go module and GitHub Actions updates. Actions are pinned by full commit SHA with a
version comment; update them with the SHA, never by retyping a tag from memory.

## Security issues

Do not open a public issue with details. See [SECURITY.md](SECURITY.md).

## License

By contributing you agree your work is licensed under the [MIT License](LICENSE).
