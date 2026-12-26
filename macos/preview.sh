#!/bin/bash
# Stage a Homebrew preview locally. Publishing is a separate step.
set -euo pipefail
cd "$(dirname "$0")/.."
version=${1:?usage: macos/preview.sh VERSION}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+-preview\.[0-9]+$ ]]
: "${MESH_WIREGUARD_COMPANION:?Provide the path of the release companion}"
[[ -x "$MESH_WIREGUARD_COMPANION" ]]
out="$PWD/.mesh-runtime/preview/$version"
mkdir -p "$out"
export MESH_VERSION="$version" MESH_BREW_PREVIEW=1
macos/build.sh | tee "$out/build.log"
app=$(tail -1 "$out/build.log")
python3 macos/smoke.py "$app" --require-wireguard
[[ "$("$app/Contents/Resources/runtime/mesh" version)" == "$version" ]]
cmp "$MESH_WIREGUARD_COMPANION" "$app/Contents/Resources/runtime/mesh-vpn"
ditto -c -k --keepParent "$app" "$out/Mesh.app.zip"
(cd "$out" && shasum -a 256 Mesh.app.zip > Mesh.app.zip.sha256)
python3 macos/make_cask.py "$out/Mesh.app.zip" "$out/tap" --preview --version "$version" \
  --url "https://github.com/ankur1603/ai-inference-mesh/releases/download/mesh-preview-v$version/Mesh.app.zip"
ruby -c "$out/tap/Casks/ai-inference-mesh.rb"
echo "$out"
