# MeshWorker for iOS

The app can load an explicitly selected Qwen3 middle-stage GGUF and evaluate
two successive Float32 activations. It uses the same llama.cpp adapter as
the desktop middle-stage worker. Each session owns its KV cache. The probe
uses CPU inference, two threads and a 512-token context. Cluster enrollment,
peer transport, model distribution and routing are future work.

## Build the native stage runtime

From the repository root, prepare the pinned desktop llama.cpp source and
the local build tools.

```sh
uv venv --python 3.11 .mesh-runtime/ios-tools
uv pip install --python .mesh-runtime/ios-tools/bin/python --only-binary :all: \
  cmake ninja -r worker/requirements-llama-stage.txt
mkdir -p .mesh-runtime/ios
git init .mesh-runtime/ios/llama-src
git -C .mesh-runtime/ios/llama-src fetch --depth 1 \
  https://github.com/ggml-org/llama.cpp.git refs/tags/v0.6.0
git -C .mesh-runtime/ios/llama-src checkout --detach FETCH_HEAD
ios/build-stage-runtime.sh iphoneos
ios/build-stage-runtime.sh iphonesimulator
```

The build script checks the source commit against the desktop installer pin.
Build with the native stage configuration. The plain Xcode project also
builds without the optional native library.

```sh
xcodebuild -project ios/MeshWorker.xcodeproj -scheme MeshWorker \
  -destination 'generic/platform=iOS Simulator' -xcconfig ios/NativeStage.xcconfig \
  ARCHS=arm64 CODE_SIGNING_ALLOWED=NO build
```

## Export and test a stage

Point the exporter at a prepared Mesh stage bundle containing
`bundle-manifest.json` and the selected `stage-NNN` shard directory.

```sh
.mesh-runtime/ios-tools/bin/python ios/export-stage.py /path/to/bundle \
  --rank 1 --out /path/to/qwen3-rank1.gguf
```

Import that GGUF in the app and choose **Run stage test…**. The test displays
the processed token count and activation width. Use Xcode signing when
installing on a physical iPhone.

To test with the same Swift runtime on the Mac, build the native library
using `ios/build-stage-runtime.sh macosx` and run the local smoke test.

```sh
native="$PWD/.mesh-runtime/ios/macosx"
xcrun swiftc -target arm64-apple-macos14 -D MESH_STAGE_NATIVE -I "$native/include" \
  ios/StageRuntime.swift ios/tests/StageSmoke.swift "$native/libMeshStageNative.a" \
  -lc++ -framework Accelerate -o "$native/StageSmoke"
"$native/StageSmoke" /path/to/qwen3-rank1.gguf
```
