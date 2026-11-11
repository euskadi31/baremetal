#!/usr/bin/env bash
# Runs the test suite with coverage and enforces the project thresholds.
#
#   scripts/coverage.sh            run tests, print the report, enforce thresholds
#   scripts/coverage.sh --report   only print the report (no enforcement)
#   COVERPROFILE=path              profile location (default: coverage.out)
#   GOFLAGS_EXTRA="-race"          extra flags for `go test`
#
# Thresholds (percent of statements), see docs/testing.md:
#   scheduler >= 90, resources >= 90, config >= 90, controller >= 85,
#   runner lifecycle state machine (internal/runner/state.go) >= 90,
#   overall business logic >= 85.
#
# "Business logic" excludes code that is not meaningfully unit-testable or is
# assessed separately: cmd/ (CLI glue), internal/app (wiring), test/ and
# internal/testutil (test helpers), internal/platform and internal/service
# (operating system wrappers, covered by platform CI jobs), generated *.pb.go,
# and files with an OS suffix (_windows.go, _darwin.go, _linux.go, _unix.go).
set -euo pipefail
export LC_ALL=C

cd "$(dirname "$0")/.."

PROFILE="${COVERPROFILE:-coverage.out}"
ENFORCE=1
[ "${1:-}" = "--report" ] && ENFORCE=0

if [ "${SKIP_TESTS:-0}" != "1" ]; then
  # shellcheck disable=SC2086
  go test ${GOFLAGS_EXTRA:-} -count=1 -covermode=atomic -coverprofile="$PROFILE" ./...
fi

MODULE="$(go list -m)"

awk -v module="$MODULE" -v enforce="$ENFORCE" '
BEGIN {
  thr["internal/scheduler"] = 90
  thr["internal/resources"] = 90
  thr["internal/config"]    = 90
  thr["internal/controller"] = 85
  thr["state.go"] = 90          # internal/runner/state.go only
  overall_min = 85
  n = split("cmd/ internal/app/ test/ internal/testutil/ internal/platform/ internal/service/", ex, " ")
}
NR == 1 { next }              # "mode:" line
{
  split($1, a, ":")
  file = a[1]
  sub("^" module "/", "", file)
  stmts = $2; hit = ($3 > 0) ? $2 : 0

  dir = file; sub("/[^/]*$", "", dir)
  base = file; sub("^.*/", "", base)

  pkg_tot[dir] += stmts; pkg_hit[dir] += hit
  if (file == "internal/runner/state.go") { st_tot += stmts; st_hit += hit }

  excluded = 0
  for (i = 1; i <= n; i++) if (index(file, ex[i]) == 1) excluded = 1
  if (file ~ /\.pb\.go$/ || file ~ /_(windows|darwin|linux|unix|other)\.go$/) excluded = 1
  if (!excluded) { all_tot += stmts; all_hit += hit }
}
END {
  fail = 0
  printf "%-34s %8s %9s\n", "PACKAGE", "COVERAGE", "THRESHOLD"
  for (d in pkg_tot) pkgs[++np] = d
  # simple insertion sort for stable output
  for (i = 2; i <= np; i++) { v = pkgs[i]; j = i - 1; while (j > 0 && pkgs[j] > v) { pkgs[j+1] = pkgs[j]; j-- } pkgs[j+1] = v }
  for (i = 1; i <= np; i++) {
    d = pkgs[i]; pct = pkg_tot[d] ? 100 * pkg_hit[d] / pkg_tot[d] : 100
    t = (d in thr) ? thr[d] : ""
    mark = ""
    if (t != "" && pct + 1e-9 < t) { mark = "  FAIL"; fail = 1 }
    printf "%-34s %7.1f%% %9s%s\n", d, pct, (t == "" ? "-" : t "%"), mark
  }
  pct = st_tot ? 100 * st_hit / st_tot : 0
  mark = (pct + 1e-9 < thr["state.go"]) ? "  FAIL" : ""
  if (mark != "") fail = 1
  printf "%-34s %7.1f%% %9s%s\n", "internal/runner/state.go", pct, thr["state.go"] "%", mark
  pct = all_tot ? 100 * all_hit / all_tot : 0
  mark = (pct + 1e-9 < overall_min) ? "  FAIL" : ""
  if (mark != "") fail = 1
  printf "%-34s %7.1f%% %9s%s\n", "OVERALL (business logic)", pct, overall_min "%", mark
  if (enforce && fail) { print "\ncoverage thresholds not met" > "/dev/stderr"; exit 1 }
}' "$PROFILE"
