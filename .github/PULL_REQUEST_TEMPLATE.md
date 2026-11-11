## Description

<!-- What does this change and why? Keep it focused: one logical change per PR. -->

## Related issue

<!-- Closes #123 / Refs #123. Open an issue first for anything larger than a small fix. -->

## Tests

<!-- What did you add or change? `make test race e2e lint` must pass locally; no credentials are needed. -->

- [ ] Tests added or updated for the behaviour change (error paths and concurrency included where relevant)
- [ ] `go test -race ./...` passes
- [ ] `golangci-lint run ./...` passes

## Platform validation

<!-- Cross-compilation proves it builds, not that it works. Tick only what you ran on real hardware/OS. -->

- [ ] Linux (amd64 / arm64)
- [ ] macOS (arm64 / amd64)
- [ ] Windows (amd64)
- [ ] Not platform-specific / not validated on a real OS (say so here):

## Breaking changes

<!-- Config schema, CLI flags, exit codes, database schema, wire protocol? Describe the migration. "None" if none. -->

## Security

- [ ] No secrets in logs, errors, fixtures or docs
- [ ] No weakening of auth, validation, isolation or cleanup-path restrictions
