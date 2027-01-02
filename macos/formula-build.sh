#!/bin/bash
# Build the menu app and portal from the release source and vendored Go modules.
set -euo pipefail
app=${1:?destination Mesh.app}
deps=${2:?runtime resource directory}
version=${3:?release version}
distribution=${4:-formula}
swift_flags=(-D MESH_FORMULA)
case "$distribution" in
    formula) updater=macos/formula-update.sh ;;
    cask)
        swift_flags+=(-D MESH_CASK)
        updater=macos/brew-update.sh
        if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
            echo "The cask build requires a stable version such as 0.1.0." >&2
            exit 1
        fi
        ;;
    *) echo "Expected formula or cask distribution." >&2; exit 1 ;;
esac
if [[ -e "$app" || -L "$app" ]]; then
    echo "Build destination already exists: $app" >&2
    exit 1
fi
companion="$deps/mesh-vpn"
if [[ ! -f "$companion" || ! -x "$companion" ]]; then
    echo "The bundled runtime must provide an executable mesh-vpn companion." >&2
    exit 1
fi
if ! /usr/bin/lipo -verify_arch arm64 "$companion"; then
    echo "The bundled runtime must provide an Apple silicon mesh-vpn companion." >&2
    exit 1
fi
export MACOSX_DEPLOYMENT_TARGET=14.0
resources="$app/Contents/Resources"
runtime="$resources/runtime"
mkdir -p "$app/Contents/MacOS" "$runtime/worker"
cp macos/Info.plist "$app/Contents/"
plutil -replace LSMinimumSystemVersion -string 14.0 "$app/Contents/Info.plist"
plutil -replace CFBundleShortVersionString -string "${version%%-*}" "$app/Contents/Info.plist"
plutil -insert MeshReleaseVersion -string "$version" "$app/Contents/Info.plist"
if [[ "$distribution" == cask ]]; then
    /usr/bin/python3 - "$app/Contents/Info.plist" <<'PLIST'
import plistlib
from pathlib import Path
import sys

path = Path(sys.argv[1])
info = plistlib.loads(path.read_bytes())
info = {key: value for key, value in info.items() if not key.startswith("SU")}
info["MeshHomebrewCask"] = True
path.write_bytes(plistlib.dumps(info))
PLIST
fi
cp "$updater" "$resources/brew-update.sh"
cp -R "$deps/python" "$deps/mesh-runtime.json" "$runtime/"
if [[ "$distribution" == cask ]]; then
    # These unused Tcl modules carry non-relocatable library paths.
    rm -rf "$runtime/python/lib/itcl4.3.5" "$runtime/python/lib/thread3.0.4"
    find "$runtime/python" -type d -name __pycache__ -prune -exec rm -rf {} +
fi
install -m 755 "$companion" "$runtime/mesh-vpn"
if ! "$runtime/mesh-vpn" bootstrap request -h >/dev/null 2>&1; then
    echo "The bundled mesh-vpn cannot run the enrollment bootstrap command." >&2
    exit 1
fi
for file in worker/*.py; do
    case "$file" in worker/test_*|worker/vllm_stage_worker.py) continue;; esac
    cp "$file" "$runtime/worker/"
done
# Use the Go 1.26 language baseline with the installed Homebrew patch release.
sed 's/^go 1\.26\.[0-9]*$/go 1.26.0/' go.mod > local.mod
ldflags="-X main.version=$version"
if [[ -n "${MESH_BUILD_PUBLIC_DIRECTORY_URL:-}" ]]; then
    if [[ ! "$MESH_BUILD_PUBLIC_DIRECTORY_URL" =~ ^https://[^[:space:]\"\']+$ ]]; then
        echo "MESH_BUILD_PUBLIC_DIRECTORY_URL must be an HTTPS URL without whitespace or quotes." >&2
        exit 1
    fi
    ldflags+=" -X main.defaultPublicDirectoryURL=$MESH_BUILD_PUBLIC_DIRECTORY_URL"
fi
GOTOOLCHAIN=local CGO_ENABLED=1 go build -mod=vendor -modfile=local.mod -trimpath -buildvcs=false \
    -ldflags "$ldflags" -o "$runtime/mesh" ./cmd/mesh
/usr/bin/xcrun swiftc "${swift_flags[@]}" -O -target arm64-apple-macos14 \
    -module-cache-path "$PWD/.swift-cache" macos/main.swift macos/Recovery.swift -o "$app/Contents/MacOS/Mesh"
codesign --force --sign - "$app"
codesign --verify --strict "$app"
