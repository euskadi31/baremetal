#!/usr/bin/env bash
# Tests scripts/install.sh against a local fake release tree served over HTTP.
# No external network, no credentials, nothing outside a temp directory is
# touched. INSTALL_SHELL=dash runs the installer under another POSIX shell.
# Requires python3 (for http.server), tar and a sha256 tool.
set -euo pipefail

cd "$(dirname "$0")/.."
INSTALL="$PWD/scripts/install.sh"

WORK="$(mktemp -d)"
SERVER_PID=""
cleanup() {
  [ -n "$SERVER_PID" ] && kill "$SERVER_PID" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

pass=0
fail=0
ok()   { pass=$((pass + 1)); echo "ok   - $1"; }
bad()  { fail=$((fail + 1)); echo "FAIL - $1"; }
check() { # check "name" command...
  local name="$1"; shift
  if "$@"; then ok "$name"; else bad "$name"; fi
}

sha() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}

# ---- fake release tree ---------------------------------------------------------

mk_release() { # mk_release <tag> <os> <arch> [corrupt-checksum]
  local tag="$1" os="$2" arch="$3" corrupt="${4:-}" plain="${1#v}"
  local dir="$WORK/site/dl/$tag" stage="$WORK/stage-$tag-$os-$arch"
  mkdir -p "$dir" "$stage"
  cat > "$stage/baremetal" <<BIN
#!/bin/sh
case "\$1" in
  version) echo "baremetal $plain (fake)";;
  *) echo "fake baremetal ran: \$*";;
esac
BIN
  chmod +x "$stage/baremetal"
  echo "MIT" > "$stage/LICENSE"
  local archive="baremetal_${plain}_${os}_${arch}.tar.gz"
  tar -czf "$dir/$archive" -C "$stage" baremetal LICENSE
  local sum; sum="$(sha "$dir/$archive")"
  [ -n "$corrupt" ] && sum="0000000000000000000000000000000000000000000000000000000000000000"
  echo "$sum  $archive" >> "$dir/checksums.txt"
}

mkdir -p "$WORK/site/api/repos/euskadi31/baremetal/releases"
printf '{"tag_name": "v0.2.0", "name": "v0.2.0"}\n' > "$WORK/site/api/repos/euskadi31/baremetal/releases/latest"

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in x86_64|amd64) arch=amd64;; *) arch=arm64;; esac

mk_release v0.2.0 "$os" "$arch"
mk_release v0.1.0 "$os" "$arch"
mk_release v0.3.0-bad "$os" "$arch" corrupt

# Release whose checksums.txt lacks the archive.
mkdir -p "$WORK/site/dl/v0.4.0"
cp "$WORK/site/dl/v0.2.0/baremetal_0.2.0_${os}_${arch}.tar.gz" "$WORK/site/dl/v0.4.0/baremetal_0.4.0_${os}_${arch}.tar.gz"
echo "deadbeef  something_else.tar.gz" > "$WORK/site/dl/v0.4.0/checksums.txt"

PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
(cd "$WORK/site" && python3 -m http.server "$PORT" --bind 127.0.0.1 >/dev/null 2>&1) &
SERVER_PID=$!
for _ in $(seq 1 50); do
  python3 -c "import urllib.request,sys; urllib.request.urlopen('http://127.0.0.1:$PORT/api/repos/euskadi31/baremetal/releases/latest')" 2>/dev/null && break
  sleep 0.1
done

export BAREMETAL_API_BASE="http://127.0.0.1:$PORT/api"
export BAREMETAL_RELEASE_BASE="http://127.0.0.1:$PORT/dl"

run() { # run <home> args...   (isolated HOME, output captured)
  local home="$1"; shift
  HOME="$home" "${INSTALL_SHELL:-sh}" "$INSTALL" "$@"
}

# ---- tests ------------------------------------------------------------------

H1="$WORK/h1"; mkdir -p "$H1"
out="$(run "$H1" 2>&1)" || { echo "$out"; bad "default install (latest) succeeded"; }
check "latest release resolved and installed" test -x "$H1/.local/bin/baremetal"
check "installed binary is v0.2.0" sh -c "'$H1/.local/bin/baremetal' version | grep -q 'baremetal 0.2.0'"
check "output mentions checksum verification" sh -c "echo '$out' | grep -q 'Checksum verified'"
check "no temp directories left behind" sh -c "! ls '${TMPDIR:-/tmp}'/baremetal-install.* >/dev/null 2>&1"

# Upgrade/downgrade keeps the previous binary.
run "$H1" --version v0.1.0 >/dev/null 2>&1 || bad "explicit --version install"
check "--version honoured" sh -c "'$H1/.local/bin/baremetal' version | grep -q 'baremetal 0.1.0'"
check "previous binary kept" sh -c "'$H1/.local/bin/baremetal.previous' version | grep -q 'baremetal 0.2.0'"

# Version without leading v is accepted.
H2="$WORK/h2"; mkdir -p "$H2"
run "$H2" --version 0.2.0 >/dev/null 2>&1 || bad "version without v prefix"
check "0.2.0 installed" test -x "$H2/.local/bin/baremetal"

# Checksum mismatch fails closed and installs nothing.
H3="$WORK/h3"; mkdir -p "$H3"
if run "$H3" --version v0.3.0-bad >"$WORK/bad.out" 2>&1; then bad "checksum mismatch must fail"; else ok "checksum mismatch rejected"; fi
check "mismatch message is explicit" grep -q 'checksum mismatch' "$WORK/bad.out"
check "nothing installed after mismatch" test ! -e "$H3/.local/bin/baremetal"

# Missing checksum entry also fails closed.
H4="$WORK/h4"; mkdir -p "$H4"
if run "$H4" --version v0.4.0 >"$WORK/missing.out" 2>&1; then bad "missing checksum must fail"; else ok "missing checksum entry rejected"; fi
check "nothing installed without checksum" test ! -e "$H4/.local/bin/baremetal"

# Unknown release.
H5="$WORK/h5"; mkdir -p "$H5"
if run "$H5" --version v9.9.9 >/dev/null 2>&1; then bad "unknown release must fail"; else ok "unknown release fails"; fi

# Dry run changes nothing and downloads nothing.
H6="$WORK/h6"; mkdir -p "$H6"
run "$H6" --dry-run --version v0.2.0 >"$WORK/dry.out" 2>&1 || bad "dry run exit status"
check "dry run installs nothing" test ! -e "$H6/.local/bin/baremetal"
check "dry run says so" grep -q 'Dry run' "$WORK/dry.out"

# Refuse to overwrite a foreign file.
H7="$WORK/h7"; mkdir -p "$H7/.local/bin"
printf '#!/bin/sh\necho not-ours\n' > "$H7/.local/bin/baremetal"; chmod +x "$H7/.local/bin/baremetal"
if run "$H7" --version v0.2.0 >"$WORK/foreign.out" 2>&1; then bad "must not overwrite a foreign binary"; else ok "foreign binary not overwritten"; fi
check "foreign binary untouched" sh -c "'$H7/.local/bin/baremetal' | grep -q not-ours"

# Custom --bin-dir.
H8="$WORK/h8"; mkdir -p "$H8"
run "$H8" --version v0.2.0 --bin-dir "$H8/custom/bin" >/dev/null 2>&1 || bad "--bin-dir install"
check "--bin-dir honoured" test -x "$H8/custom/bin/baremetal"

# Pass-through arguments run the installed binary; --no-init suppresses it.
H9="$WORK/h9"; mkdir -p "$H9"
out="$(run "$H9" --version v0.2.0 -- init --github https://github.com/o/r 2>&1)" || bad "pass-through run"
check "arguments passed to baremetal" sh -c "echo '$out' | grep -q 'fake baremetal ran: init --github https://github.com/o/r'"
H10="$WORK/h10"; mkdir -p "$H10"
out="$(run "$H10" --version v0.2.0 --no-init -- init --github https://github.com/o/r 2>&1)" || bad "--no-init run"
check "--no-init does not run baremetal" sh -c "! echo '$out' | grep -q 'fake baremetal ran'"

# Invalid input is rejected before any network access.
if run "$WORK" --version 'v1;rm -rf /' >/dev/null 2>&1; then bad "malicious version must be rejected"; else ok "malicious version rejected"; fi
if BAREMETAL_UNAME_S=FreeBSD run "$WORK" --dry-run --version v0.2.0 >/dev/null 2>&1; then bad "unsupported OS must fail"; else ok "unsupported OS rejected"; fi
if BAREMETAL_UNAME_M=riscv64 run "$WORK" --dry-run --version v0.2.0 >/dev/null 2>&1; then bad "unsupported arch must fail"; else ok "unsupported arch rejected"; fi

echo
echo "install.sh tests: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
