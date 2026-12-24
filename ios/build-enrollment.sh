#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
platform=${1:?Provide iphoneos or iphonesimulator}
case "$platform" in
  iphoneos) target=arm64-apple-ios16.0 ;;
  iphonesimulator) target=arm64-apple-ios16.0-simulator ;;
  *) exit 2 ;;
esac
sdk=$(xcrun --sdk "$platform" --show-sdk-path)
clang=$(xcrun --sdk "$platform" --find clang)
out="$PWD/.mesh-runtime/ios/$platform"
mkdir -p "$out/enrollment"
GOOS=ios GOARCH=arm64 CGO_ENABLED=1 CC="$clang" \
  CGO_CFLAGS="-target $target -isysroot $sdk" \
  CGO_LDFLAGS="-target $target -isysroot $sdk" \
  go build -trimpath -buildmode=c-archive -o "$out/enrollment/libMeshEnrollment.a" ./ios/bridge
cat > "$out/enrollment/module.modulemap" <<'MAP'
module MeshEnrollmentNative {
    header "libMeshEnrollment.h"
    export *
}
MAP
