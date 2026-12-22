#!/usr/bin/env bash
# Runs, locally, every gate that CI (ci.yml) and the platform tests
# (platform.yml) enforce, plus a short repetition of the timing-sensitive
# packages to catch flaky tests before CI does. Run it before every push:
#
#   scripts/gates.sh           all gates (host + Linux in Docker)
#   GATES_STRESS=5 scripts/gates.sh   repeat the timing-sensitive packages 5 times (default 3)
#   GATES_NO_DOCKER=1 scripts/gates.sh  skip the Linux/dash/PowerShell gates (NOT enough before a push)
#
# Needs: Go (version from go.mod), golangci-lint, shellcheck, Docker (Linux,
# dash and PowerShell gates). Windows itself cannot run here: test-install.ps1
# and the Windows test job only run in CI (the scripts are parsed here).
set -uo pipefail
export LC_ALL=C

cd "$(dirname "$0")/.." || exit 1

GO_VERSION="$(go mod edit -json | sed -n 's/.*"Go": "\(.*\)".*/\1/p')"
VULN_VERSION="$(sed -n 's/^ *GOVULNCHECK_VERSION: *//p' .github/workflows/ci.yml)"
STRESS="${GATES_STRESS:-3}"
FLAKY="./internal/agent/ ./internal/controller/ ./internal/rpc/ ./test/..."
LOGS="$(mktemp -d)"
FAILED=()

gate() { # gate NAME COMMAND...: run, keep the log, report
  local name="$1"
  shift

  if "$@" >"$LOGS/$name.log" 2>&1; then
    printf 'ok    %s\n' "$name"
  else
    printf 'FAIL  %s (log: %s)\n' "$name" "$LOGS/$name.log"
    tail -n 25 "$LOGS/$name.log" | sed 's/^/      /'
    FAILED+=("$name")
  fi
}

no_output() { local out; out="$("$@" 2>&1)"; [ -z "$out" ] || { echo "$out"; return 1; }; }

tidy_check() {
  cp go.mod "$LOGS/go.mod" && cp go.sum "$LOGS/go.sum"
  go mod tidy && diff -u "$LOGS/go.mod" go.mod && diff -u "$LOGS/go.sum" go.sum
  local rc=$?
  cp "$LOGS/go.mod" go.mod && cp "$LOGS/go.sum" go.sum

  return $rc
}

lint_all() {
  local rc=0
  for os in linux darwin windows; do
    echo "== GOOS=$os"
    GOOS=$os golangci-lint run ./... || rc=1
  done

  return $rc
}

vet_all() {
  go vet ./... && go vet -tags realgithub ./test/realgithub/ && go vet -tags docker ./internal/executor/container &&
    GOOS=windows go vet ./... && GOOS=linux go vet ./...
}

cross() {
  for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
    GOOS=${t%/*} GOARCH=${t#*/} CGO_ENABLED=0 go build -trimpath -o /dev/null ./cmd/baremetal || return 1
  done
}

shell_checks() { shellcheck -s sh scripts/install.sh && shellcheck scripts/*.sh; }

# Linux, as CI runs it (a non-root user), plus the root-only tests, dash and
# a repetition of the timing-sensitive packages. One container, sequential.
linux_gates() {
  docker run --rm -v "$PWD":/src -v baremetal-gomod:/go/pkg/mod -w /src -e GOFLAGS=-mod=readonly \
    -e STRESS="$STRESS" -e FLAKY="$FLAKY" "golang:$GO_VERSION" sh -ec '
      apt-get -qq update >/dev/null 2>&1 && apt-get -qq install -y dash >/dev/null 2>&1 || true
      useradd -m ci 2>/dev/null || true
      cp -r /src /home/ci/src
      # The host may rewrite .git/index during the copy (an editor refreshing
      # git status): rebuild it, or go cannot stamp VCS info into test binaries.
      git -C /home/ci/src status >/dev/null 2>&1 || { rm -f /home/ci/src/.git/index /home/ci/src/.git/index.lock; git -C /home/ci/src read-tree HEAD; }
      chown -R ci /home/ci/src
      # The shared module cache belongs to root: fill it before the non-root
      # tests, which cannot download a new dependency into it.
      (cd /home/ci/src && go mod download)
      echo "== linux, non-root: go test -race (CI unit/race job)"
      su ci -c "cd /home/ci/src && GOMODCACHE=/go/pkg/mod GOCACHE=/home/ci/.cache GOFLAGS=-mod=readonly /usr/local/go/bin/go test -race -count=1 ./..."
      echo "== linux, non-root: coverage thresholds"
      su ci -c "cd /home/ci/src && PATH=/usr/local/go/bin:\$PATH GOMODCACHE=/go/pkg/mod GOCACHE=/home/ci/.cache GOFLAGS=-mod=readonly ./scripts/coverage.sh"
      echo "== linux, root: root-only tests (privilege drop)"
      go test -count=1 ./internal/executor/user/
      echo "== linux: install.sh under sh and dash"
      ./scripts/test-install.sh
      INSTALL_SHELL=dash ./scripts/test-install.sh
      echo "== linux: stress x$STRESS of timing-sensitive packages"
      go test -race -count="$STRESS" $FLAKY
    '
}

# The PowerShell image is linux/amd64 only: on arm64 hosts it runs under
# emulation, which can crash or hang. Bound it and retry once.
pwsh_parse_once() {
  local name="bm-gates-pwsh-$$-$1"

  docker run --rm --name "$name" --platform linux/amd64 -v "$PWD/scripts":/s mcr.microsoft.com/powershell:latest pwsh -NoProfile -Command '
    $bad = 0
    foreach ($f in Get-ChildItem /s -Filter *.ps1) {
      $e = $null; [void][System.Management.Automation.Language.Parser]::ParseFile($f.FullName, [ref]$null, [ref]$e)
      if ($e.Count) { $bad++; $e | ForEach-Object { "$($f.Name):$($_.Extent.StartLineNumber): $($_.Message)" } } else { "parse ok: $($f.Name)" }
    }
    if ($bad) { exit 1 }' &
  local pid=$! waited=0

  while kill -0 "$pid" 2>/dev/null; do
    if [ "$waited" -ge 180 ]; then
      echo "PowerShell parse timed out after 180s (emulation); killing $name"
      docker kill "$name" >/dev/null 2>&1

      return 124
    fi

    sleep 2
    waited=$((waited + 2))
  done

  wait "$pid"
}

pwsh_parse() { pwsh_parse_once 1 || pwsh_parse_once 2; }

echo "Baremetal gates (Go $GO_VERSION, logs in $LOGS)"

# Linux runs in the background while the host gates run.
if [ -z "${GATES_NO_DOCKER:-}" ]; then
  linux_gates >"$LOGS/linux.log" 2>&1 &
  LINUX_PID=$!
fi

gate gofmt no_output gofmt -l cmd internal test
gate go-mod-tidy tidy_check
gate go-mod-verify go mod verify
gate go-vet vet_all
gate golangci-lint lint_all
gate notices ./scripts/gen-notices.sh --check
gate govulncheck go run "golang.org/x/vuln/cmd/govulncheck@$VULN_VERSION" ./...
gate cross-compile cross
gate shellcheck shell_checks
gate host-tests-race go test -race -count=1 ./...
gate host-install-sh ./scripts/test-install.sh

if [ -z "${GATES_NO_DOCKER:-}" ]; then
  gate powershell-parse pwsh_parse

  if wait "$LINUX_PID"; then
    printf 'ok    %s\n' linux
  else
    printf 'FAIL  %s (log: %s)\n' linux "$LOGS/linux.log"
    grep -E -- '--- FAIL|^FAIL|DATA RACE|FAIL -|below' "$LOGS/linux.log" | head -30 | sed 's/^/      /'
    FAILED+=(linux)
  fi
else
  echo "skip  linux, dash, powershell (GATES_NO_DOCKER set): not sufficient before a push"
fi

if [ ${#FAILED[@]} -gt 0 ]; then
  echo "GATES FAILED: ${FAILED[*]}"
  exit 1
fi

echo "All gates passed. Windows runtime tests run only in CI (platform.yml)."
