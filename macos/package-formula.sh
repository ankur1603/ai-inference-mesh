#!/bin/bash
# Run in a reviewed release checkout with Go, Python 3.11+ and uv.
set -euo pipefail
cd "$(dirname "$0")/.."
runtime=${1:?pass the absolute portable runtime directory containing mesh-vpn}
output=${2:?pass an empty output directory}
mkdir -p "$output/source/macos"
output=$(cd "$output" && pwd)
[[ ! -e "$output/runtime" && -x "$runtime/mesh-vpn" ]]
git archive HEAD go.mod go.sum cmd internal worker macos/Info.plist macos/main.swift macos/Recovery.swift \
    macos/formula-build.sh macos/formula-update.sh | tar -xf - -C "$output/source"
go mod vendor -o "$output/source/vendor"
MACOSX_DEPLOYMENT_TARGET=14.0 uv pip install --python "$runtime/python/bin/python3" \
    --target "$output/metal" --python-platform aarch64-apple-darwin \
    --only-binary :all: --no-deps mlx==0.32.1 mlx-metal==0.32.1
python3 macos/formula-runtime.py "$runtime" "$output/metal" "$output/runtime"
cd "$output"
export COPYFILE_DISABLE=1
tar -czf mesh-source.tar.gz source/{cmd,go.mod,go.sum,internal,macos,vendor,worker}
tar -czf mesh-runtime-arm64.tar.gz runtime
shasum -a 256 mesh-source.tar.gz mesh-runtime-arm64.tar.gz > SHA256SUMS
