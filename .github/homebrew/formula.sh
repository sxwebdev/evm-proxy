#!/usr/bin/env bash
# Prints the Homebrew formula of a release, from formula.rb.tmpl and the
# release's checksums.txt:
#
#   formula.sh v0.1.0 checksums.txt https://github.com/sxwebdev/evm-proxy/releases/download/v0.1.0
set -euo pipefail

name=evm-proxy
version="${1#v}"
checksums="$2"
base="$3"

[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "bad version: $1" >&2; exit 1; }

args=(-e "s|@VERSION@|${version}|g" -e "s|@BASE@|${base}|g")
for target in darwin_arm64 darwin_amd64 linux_arm64 linux_amd64; do
  archive="${name}_${version}_${target}.tar.gz"
  sha="$(awk -v f="$archive" '$2 == f { print $1 }' "$checksums")"
  [[ "$sha" =~ ^[0-9a-f]{64}$ ]] || { echo "no checksum of $archive in $checksums" >&2; exit 1; }
  args+=(-e "s|@SHA_${target}@|${sha}|g")
done

sed "${args[@]}" "$(dirname "$0")/formula.rb.tmpl"
