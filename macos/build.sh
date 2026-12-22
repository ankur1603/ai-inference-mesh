#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
out="$PWD/.mesh-runtime/mac-build"
version=${MESH_VERSION:-0.1.0-preview.1}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-z0-9.]+)?$ ]] || exit 2
name="ai-inference-mesh-$version-darwin-arm64"
mkdir -p "$out"
if [[ ! -e "$out/$name.zip" ]]; then
    python3 scripts/package_worker.py --version "$version" --output-dir "$out"
fi
(cd "$out" && shasum -a 256 -c "$name.zip.sha256")
stage=$(mktemp -d "$out/staging.XXXXXXXX")
app="$stage/Mesh.app"
mkdir -p "$app/Contents/"{MacOS,Resources}
cp macos/Info.plist "$app/Contents/"
plutil -replace CFBundleShortVersionString -string "${version%%-*}" "$app/Contents/Info.plist"
plutil -replace CFBundleVersion -string "${GITHUB_RUN_NUMBER:-1}" "$app/Contents/Info.plist"
if [[ "${MESH_BREW_PREVIEW:-}" == 1 ]]; then
    [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+-preview\.[0-9]+$ && -z "${SPARKLE_PUBLIC_KEY:-}" ]]
    plutil -insert MeshBrewPreview -bool YES "$app/Contents/Info.plist"
    cp macos/brew-update.sh "$app/Contents/Resources/"
fi
tools=$(macos/sparkle.sh)
if [[ -n "${SPARKLE_PUBLIC_KEY:-}" ]]; then
    [[ "$SPARKLE_PUBLIC_KEY" =~ ^[A-Za-z0-9+/]{43}=$ ]] || exit 2
    plutil -insert SUPublicEDKey -string "$SPARKLE_PUBLIC_KEY" "$app/Contents/Info.plist"
fi
mkdir -p "$app/Contents/Frameworks"
ditto "$tools/Sparkle.framework" "$app/Contents/Frameworks/Sparkle.framework"
cp "$tools/LICENSE" "$app/Contents/Resources/Sparkle-LICENSE.txt"
xcrun swiftc -F "$tools" -framework Sparkle -Xlinker -rpath -Xlinker '@executable_path/../Frameworks' -O -target arm64-apple-macos13 -module-cache-path "$out/swift-cache" macos/main.swift -o "$app/Contents/MacOS/Mesh"
unzip -q "$out/$name.zip" -x "$name/worker/*" -d "$stage"
runtime="$app/Contents/Resources/runtime"
mv "$stage/$name" "$runtime"
# Always include current source even when reusing a portable Python archive.
go build -trimpath -ldflags "-X main.version=$version" -o "$runtime/mesh" ./cmd/mesh
python3 scripts/copy_worker.py "$runtime/worker"
if [[ -n "${MESH_WIREGUARD_COMPANION:-}" ]]; then
    install -m 755 "$MESH_WIREGUARD_COMPANION" "$runtime/mesh-vpn"
    "$runtime/mesh-vpn" bootstrap request -h >/dev/null 2>&1
fi
"$runtime/python/bin/python3" -I -B -c 'import mlx.core, mlx_lm'
codesign --force --sign - "$app"
codesign --verify --strict "$app"
echo "$app"
