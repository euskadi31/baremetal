#!/bin/sh
# Assembles the static site into website/dist (the Cloudflare Pages output
# directory): the page, its assets, and the installers served as /install.sh
# and /install.ps1. No framework and no dependencies: only POSIX sh.
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
out="$root/website/dist"

rm -rf "$out"
mkdir -p "$out"

# Everything in website/ except the build output and files that are not part of the site.
for f in index.html style.css favicon.svg robots.txt _headers; do
  [ -f "$root/website/$f" ] && cp "$root/website/$f" "$out/$f"
done

cp "$root/scripts/install.sh" "$root/scripts/install.ps1" "$out/"

echo "site assembled in $out"
