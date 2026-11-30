#!/bin/sh
# Baremetal installer for Linux and macOS.
#
#   curl -fsSL https://baremetal.tools/install.sh | sh
#   curl -fsSL https://baremetal.tools/install.sh | sh -s -- --version v0.1.0
#   curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- init --github https://github.com/OWNER/REPO
#   curl -fsSL https://baremetal.tools/install.sh | sh -s -- -- join --controller HOST:PORT --token TOKEN
#
# What it does (and nothing else):
#   1. detects OS and CPU architecture
#   2. resolves a published GitHub release of euskadi31/baremetal
#   3. downloads the matching archive and checksums.txt into a temporary directory
#   4. VERIFIES the archive SHA-256 against checksums.txt (aborts on any mismatch)
#   5. installs the `baremetal` binary into a directory (default ~/.local/bin),
#      keeping the previous binary as `baremetal.previous`
#   6. optionally runs `baremetal <args>` if you pass arguments after `--`
#
# It never edits shell profiles, never starts services, and only uses sudo with
# --system when the target directory is not writable (and tells you first).
# Read docs/installation.md for the exact list of changes.
#
# Releases are not code-signed or notarized; integrity comes from the checksum
# published alongside the archive over HTTPS.

set -eu

REPO="euskadi31/baremetal"
API_BASE="${BAREMETAL_API_BASE:-https://api.github.com}"
RELEASE_BASE="${BAREMETAL_RELEASE_BASE:-https://github.com/${REPO}/releases/download}"

VERSION=""
BIN_DIR=""
SYSTEM=0
DRY_RUN=0
NO_INIT=0

say()  { printf '%s\n' "$*"; }
err()  { printf 'error: %s\n' "$*" >&2; }
die()  { err "$*"; exit 1; }

usage() {
  cat <<'USAGE'
Usage: install.sh [options] [-- <baremetal arguments>]

Options:
  --version VERSION   install a specific release tag, e.g. v0.1.0 (default: latest)
  --bin-dir DIR       install into DIR (default: $HOME/.local/bin)
  --system            install into /usr/local/bin (uses sudo only if needed)
  --dry-run           show what would happen; download and change nothing
  --no-init           never run baremetal after installing, even if arguments follow
  -h, --help          show this help

Arguments after `--` are passed to the installed binary, e.g.
  install.sh -- init --github https://github.com/OWNER/REPO
  install.sh -- join --controller HOST:PORT --token TOKEN
USAGE
}

while [ $# -gt 0 ]; do
  case "$1" in
    --version)   [ $# -ge 2 ] || die "--version needs a value"; VERSION="$2"; shift 2 ;;
    --version=*) VERSION="${1#--version=}"; shift ;;
    --bin-dir)   [ $# -ge 2 ] || die "--bin-dir needs a value"; BIN_DIR="$2"; shift 2 ;;
    --bin-dir=*) BIN_DIR="${1#--bin-dir=}"; shift ;;
    --system)    SYSTEM=1; shift ;;
    --dry-run)   DRY_RUN=1; shift ;;
    --no-init)   NO_INIT=1; shift ;;
    -h|--help)   usage; exit 0 ;;
    --)          shift; break ;;
    *)           usage >&2; die "unknown option: $1" ;;
  esac
done

# ---- platform ---------------------------------------------------------------

uname_s="${BAREMETAL_UNAME_S:-$(uname -s)}"
uname_m="${BAREMETAL_UNAME_M:-$(uname -m)}"

case "$uname_s" in
  Linux)  OS=linux ;;
  Darwin) OS=darwin ;;
  *) die "unsupported operating system: $uname_s (use scripts/install.ps1 on Windows)" ;;
esac

case "$uname_m" in
  x86_64|amd64)  ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "unsupported CPU architecture: $uname_m (supported: amd64, arm64)" ;;
esac

# ---- tools ------------------------------------------------------------------

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
  fetch_stdout() { curl -fsSL --retry 3 "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -q -O "$2" "$1"; }
  fetch_stdout() { wget -q -O - "$1"; }
else
  die "need curl or wget to download releases"
fi

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$1" | awk '{print $NF}'
  else
    die "need sha256sum, shasum or openssl to verify the download"
  fi
}

command -v tar >/dev/null 2>&1 || die "need tar to unpack the release"

# ---- version ----------------------------------------------------------------

if [ -z "$VERSION" ]; then
  say "Resolving the latest Baremetal release..."
  meta="$(fetch_stdout "${API_BASE}/repos/${REPO}/releases/latest")" \
    || die "could not query the latest release. No release may be published yet, or GitHub is unreachable. Retry with --version vX.Y.Z (see https://github.com/${REPO}/releases)"
  VERSION="$(printf '%s' "$meta" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  [ -n "$VERSION" ] || die "could not determine the latest release tag; retry with --version vX.Y.Z"
fi

case "$VERSION" in
  v[0-9]*) ;;
  [0-9]*)  VERSION="v${VERSION}" ;;
  *) die "invalid version '$VERSION' (expected something like v0.1.0)" ;;
esac
# Restrict to characters that are safe in file names and URLs.
case "$VERSION" in
  *[!A-Za-z0-9._+-]*) die "invalid version '$VERSION'" ;;
esac

PLAIN_VERSION="${VERSION#v}"
ARCHIVE="baremetal_${PLAIN_VERSION}_${OS}_${ARCH}.tar.gz"
ARCHIVE_URL="${RELEASE_BASE}/${VERSION}/${ARCHIVE}"
SUMS_URL="${RELEASE_BASE}/${VERSION}/checksums.txt"

# ---- target -----------------------------------------------------------------

if [ -z "$BIN_DIR" ]; then
  if [ "$SYSTEM" -eq 1 ]; then
    BIN_DIR="/usr/local/bin"
  else
    [ -n "${HOME:-}" ] || die "HOME is not set; pass --bin-dir"
    BIN_DIR="${HOME}/.local/bin"
  fi
fi
TARGET="${BIN_DIR}/baremetal"

say "Baremetal ${VERSION} for ${OS}/${ARCH}"
say "  archive:  ${ARCHIVE_URL}"
say "  checksum: ${SUMS_URL}"
say "  install:  ${TARGET}"

if [ "$DRY_RUN" -eq 1 ]; then
  say ""
  say "Dry run: nothing was downloaded or changed."
  if [ -e "$TARGET" ]; then say "An existing ${TARGET} would be kept as ${TARGET}.previous."; fi
  if [ "$#" -gt 0 ] && [ "$NO_INIT" -eq 0 ]; then say "Afterwards it would run: ${TARGET} $*"; fi
  exit 0
fi

# ---- safety: do not clobber something that is not Baremetal ------------------

if [ -e "$TARGET" ] || [ -L "$TARGET" ]; then
  [ -f "$TARGET" ] && [ ! -L "$TARGET" ] \
    || die "${TARGET} exists and is not a regular file; refusing to overwrite it"
  if ! "$TARGET" version 2>/dev/null | grep -qi 'baremetal'; then
    die "${TARGET} exists but does not look like Baremetal; refusing to overwrite it (use --bin-dir to install elsewhere)"
  fi
fi

# ---- download and verify ----------------------------------------------------

TMP="$(mktemp -d "${TMPDIR:-/tmp}/baremetal-install.XXXXXX")" || die "cannot create a temporary directory"
trap 'rm -rf "$TMP"' EXIT INT TERM HUP

say "Downloading..."
fetch "$ARCHIVE_URL" "$TMP/$ARCHIVE" || die "download failed: ${ARCHIVE_URL} (does release ${VERSION} exist for ${OS}/${ARCH}?)"
fetch "$SUMS_URL" "$TMP/checksums.txt" || die "download failed: ${SUMS_URL}"

# checksums.txt lines look like: "<sha256>  <file name>"
expected="$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*" f {print $1; exit}' "$TMP/checksums.txt")"
[ -n "$expected" ] || die "no checksum for ${ARCHIVE} in checksums.txt; refusing to install an unverified binary"
actual="$(sha256_of "$TMP/$ARCHIVE")"
if [ "$expected" != "$actual" ]; then
  die "checksum mismatch for ${ARCHIVE}: expected ${expected}, got ${actual}. Nothing was installed."
fi
say "Checksum verified (sha256 ${actual})."

# Extract only the one file we expect; the archive may contain docs and licenses.
tar -xzf "$TMP/$ARCHIVE" -C "$TMP" baremetal || die "the archive does not contain a 'baremetal' binary"
[ -f "$TMP/baremetal" ] || die "extraction did not produce a baremetal binary"
chmod 755 "$TMP/baremetal"

# Sanity check: the binary must run on this machine before it replaces anything.
"$TMP/baremetal" version >/dev/null 2>&1 || die "the downloaded binary does not run on this system (${OS}/${ARCH})"

# ---- install ----------------------------------------------------------------

SUDO=""
if [ ! -d "$BIN_DIR" ]; then
  if mkdir -p "$BIN_DIR" 2>/dev/null; then :; elif [ "$SYSTEM" -eq 1 ]; then SUDO="sudo"; else die "cannot create ${BIN_DIR}"; fi
fi
if [ -z "$SUDO" ] && [ ! -w "$BIN_DIR" ]; then
  if [ "$SYSTEM" -eq 1 ] && [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1; then
    SUDO="sudo"
  else
    die "${BIN_DIR} is not writable. Choose a directory you own with --bin-dir, or use --system as an administrator."
  fi
fi
if [ -n "$SUDO" ]; then
  say "Administrator rights are needed only to write into ${BIN_DIR}; sudo will ask for your password."
  $SUDO mkdir -p "$BIN_DIR"
fi

STAGED="${BIN_DIR}/.baremetal.new.$$"
$SUDO cp "$TMP/baremetal" "$STAGED"
$SUDO chmod 755 "$STAGED"

if [ -f "$TARGET" ]; then
  $SUDO cp -p "$TARGET" "${TARGET}.previous"
  say "Previous binary kept as ${TARGET}.previous"
fi
$SUDO mv -f "$STAGED" "$TARGET" # atomic on the same filesystem

say "Installed: $("$TARGET" version 2>/dev/null | head -n 1)"

case ":${PATH:-}:" in
  *":${BIN_DIR}:"*) ;;
  *) say ""; say "Note: ${BIN_DIR} is not on your PATH. Add it, for example:"
     say "  export PATH=\"${BIN_DIR}:\$PATH\"" ;;
esac

# ---- hand over --------------------------------------------------------------

if [ "$#" -gt 0 ] && [ "$NO_INIT" -eq 0 ]; then
  say ""
  say "Running: baremetal $*"
  rm -rf "$TMP"; trap - EXIT INT TERM HUP # exec replaces the shell, so clean up first
  # With `curl ... | sh` our stdin is the script itself: give baremetal the
  # terminal so `init` can ask questions (the token prompt). Keep stdin when
  # there is no terminal (CI, --yes), where init must not prompt anyway.
  # The probe runs in a subshell: a failed redirection on a special built-in
  # makes dash (POSIX) exit the whole script.
  if [ ! -t 0 ] && ( : </dev/tty ) 2>/dev/null; then
    exec "$TARGET" "$@" </dev/tty
  fi
  exec "$TARGET" "$@"
fi

say ""
say "Next steps:"
say "  ${TARGET} init --github https://github.com/OWNER/REPO     # first machine"
say "  ${TARGET} join --controller HOST:PORT --token TOKEN        # add a machine to an existing fleet"
