#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"
scratch="$root/.mesh-runtime/ios"
source="$scratch/llama-src"
cmake="${MESH_IOS_CMAKE:-$root/.mesh-runtime/ios-tools/bin/cmake}"
ninja="${MESH_IOS_NINJA:-$root/.mesh-runtime/ios-tools/bin/ninja}"
platform=${1:?Provide macosx, iphoneos or iphonesimulator}
case "$platform" in
  macosx) system=Darwin; minimum=14.0 ;;
  iphoneos|iphonesimulator) system=iOS; minimum=16.0 ;;
  *) exit 2 ;;
esac
pinned=$(sed -n 's/^LLAMA_COMMIT = "\([^"]*\)"/\1/p' scripts/install.py)
test -n "$pinned"
test "$(git -C "$source" rev-parse HEAD)" = "$pinned"
build="$scratch/$platform"
"$cmake" -S worker/llama_stage -B "$build" -G Ninja \
    -DCMAKE_MAKE_PROGRAM="$ninja" -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_SYSTEM_NAME="$system" -DCMAKE_OSX_SYSROOT="$platform" \
    -DCMAKE_OSX_ARCHITECTURES=arm64 -DCMAKE_OSX_DEPLOYMENT_TARGET="$minimum" \
    -DMESH_LLAMA_SOURCE="$source" -DMESH_PORTABLE_STAGE=ON -DMESH_STATIC_STAGE=ON
"$cmake" --build "$build" --parallel 4 --target mesh_llama_stage
mkdir -p "$build/include"
cp worker/llama_stage/mesh_stage.h "$build/include/"
cat > "$build/include/module.modulemap" <<'MAP'
module MeshStageNative {
    header "mesh_stage.h"
    export *
}
MAP
archives=()
while IFS= read -r lib; do archives+=("$lib"); done < <(
    find "$build" -type f \( -name libmesh_llama_stage.a -o -name libllama.a -o -name 'libggml*.a' \) | sort
)
test "${#archives[@]}" -ge 4
libtool -static -o "$build/libMeshStageNative.a" "${archives[@]}"
