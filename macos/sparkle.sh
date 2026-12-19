#!/bin/bash
# Fetch the same release for the embedded framework and the signing tools.
set -euo pipefail
cd "$(dirname "$0")/.."
dir="$PWD/.mesh-runtime/mac-build"
mkdir -p "$dir"
version=2.11.0
sha=34940e60a4f8a0b1c3bcbb8a6ecc15a0708b55d0b667e9a3bfc732df354bb89e
archive="$dir/Sparkle-$version.tar.xz"
if [[ ! -f "$archive" ]]; then
    curl -fsSL --retry 3 "https://github.com/sparkle-project/Sparkle/releases/download/$version/Sparkle-$version.tar.xz" -o "$archive.part"
    mv "$archive.part" "$archive"
fi
echo "$sha  $archive" | shasum -a 256 -c - >&2
tools=$(mktemp -d "$dir/sparkle.XXXXXXXX")
tar -xf "$archive" -C "$tools"
echo "$tools"
