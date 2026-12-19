#!/bin/bash
# Generate one stable-channel entry for the exact ZIP published to GitHub.
set -euo pipefail
: "${SPARKLE_PRIVATE_KEY:?A Sparkle signing key is required}"
archive=$1
prefix=$2
target=$3
[[ "$prefix" == https://*/ && -f "$archive" ]]
tools=$(macos/sparkle.sh)
work=$(mktemp -d "${TMPDIR:-/tmp}/mesh-feed.XXXXXXXX")
cp "$archive" "$work/Mesh.app.zip"
mkdir -p "$(dirname "$target")"
printf %s "$SPARKLE_PRIVATE_KEY" | "$tools/bin/generate_appcast" --ed-key-file - \
  --maximum-deltas 0 --download-url-prefix "$prefix" -o "$work/mesh.xml" "$work"
printf %s "$SPARKLE_PRIVATE_KEY" | "$tools/bin/sign_update" --ed-key-file - --verify "$work/mesh.xml"
python3 macos/verify_feed.py "$work/mesh.xml" "$archive" "$prefix"
cp "$work/mesh.xml" "$target"
