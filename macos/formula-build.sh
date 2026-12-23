#!/bin/bash
# Build the menu app and portal from the release source and vendored Go modules.
set -euo pipefail
app=${1:?destination Mesh.app}
deps=${2:?runtime resource directory}
version=${3:?release version}
export MACOSX_DEPLOYMENT_TARGET=14.0
resources="$app/Contents/Resources"
runtime="$resources/runtime"
mkdir -p "$app/Contents/MacOS" "$runtime/worker"
cp macos/Info.plist "$app/Contents/"
plutil -replace LSMinimumSystemVersion -string 14.0 "$app/Contents/Info.plist"
plutil -replace CFBundleShortVersionString -string "${version%%-*}" "$app/Contents/Info.plist"
plutil -insert MeshReleaseVersion -string "$version" "$app/Contents/Info.plist"
cp macos/formula-update.sh "$resources/brew-update.sh"
cp -R "$deps/python" "$deps/mesh-runtime.json" "$deps/mesh-vpn" "$runtime/"
for file in worker/*.py; do
    case "$file" in worker/test_*|worker/vllm_stage_worker.py) continue;; esac
    cp "$file" "$runtime/worker/"
done
# Use the Go 1.26 language baseline with the installed Homebrew patch release.
sed 's/^go 1\.26\.[0-9]*$/go 1.26.0/' go.mod > local.mod
GOTOOLCHAIN=local CGO_ENABLED=1 go build -mod=vendor -modfile=local.mod -trimpath -buildvcs=false \
    -ldflags "-X main.version=$version" -o "$runtime/mesh" ./cmd/mesh
/usr/bin/xcrun swiftc -D MESH_FORMULA -O -target arm64-apple-macos14 \
    -module-cache-path "$PWD/.swift-cache" macos/main.swift macos/Recovery.swift -o "$app/Contents/MacOS/Mesh"
codesign --force --sign - "$app"
codesign --verify --strict "$app"
