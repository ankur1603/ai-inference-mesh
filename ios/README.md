# MeshWorker for iOS

The app can verify a Qwen3 middle-stage GGUF against its local stage manifest and evaluate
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

The exporter writes a GGUF and a matching `.mesh-stage.json` manifest.
Import a manifest from a trusted source with **Select stage manifest…**.
Choose **Verify and run stage…** and select the named GGUF. The app checks
its size and SHA-256 before opening a private copy and validates the runtime
activation width. The test displays processed tokens and width. Enrollment
and verifying a cluster-signed assignment are still separate work. Use
Xcode signing when installing on a physical iPhone.

To test with the same Swift runtime on the Mac, build the native library
using `ios/build-stage-runtime.sh macosx` and run the local smoke test.

```sh
native="$PWD/.mesh-runtime/ios/macosx"
xcrun swiftc -target arm64-apple-macos14 -D MESH_STAGE_NATIVE -I "$native/include" \
  ios/StageRuntime.swift ios/StageIPC.swift ios/StageArtifact.swift ios/StageAssignment.swift ios/tests/StageSmoke.swift "$native/libMeshStageNative.a" \
  -lc++ -framework Accelerate -o "$native/StageSmoke"
"$native/StageSmoke" /path/to/qwen3-rank1.gguf
```

The probe uses the private stage session contract for opening a session,
processing activations and releasing state. The smoke binary also accepts
these frames over standard input and output in test mode. Use the existing
Python framing implementation to check interoperability:

```sh
python3 ios/tests/check-stage-ipc.py "$native/StageSmoke" /path/to/qwen3-rank1.gguf \
  --width 1024  # Use the activation width printed by StageSmoke.
```

This local test does not register a peer or advertise a model.


## Test a Mesh route with the simulator in the middle

Build the native stage library for the simulator, then boot an iPhone
simulator and use a dedicated debug app identifier:

```sh
build=$(mktemp -d)
xcodebuild -project ios/MeshWorker.xcodeproj -scheme MeshWorker \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath "$build" \
  -xcconfig ios/NativeStage.xcconfig ARCHS=arm64 CODE_SIGNING_ALLOWED=NO \
  PRODUCT_BUNDLE_IDENTIFIER=local.ankur.MeshWorker.RouteTest build
.venv/bin/python ios/tests/check-simulator-route.py \
  "$build/Build/Products/Debug-iphonesimulator/MeshWorker.app"
```

The runner builds a small deterministic Qwen3 model, packages its middle
stage, and serves just that stage and an owner-signed assignment on
localhost. The runner supplies the test cluster key and expected device
separately. The simulator rejects an invalid signature or assignment for a
different device before requesting stage bytes. Two MLX workers supply
the route endpoints. The test uses the real Go peer-stage
router with test credentials and a local adapter for the simulator's worker
socket. It compares generated events with a desktop-only reference route
and checks which files the simulator requested. The simulator test listener
is a debug fixture. A signed iOS device build needs cluster-authenticated
assignment, enrollment, and mobile transport before it can serve an actual
Mesh route.


## Enroll the iOS app on a LAN

Review **Terms and usage** in the app or read the [Mesh personal-use license](../internal/meshterms/personal-use-license.md) and [acceptable use policy](../internal/meshterms/acceptable-use.md) before joining.

Build the optional Go enrollment library for the same target as the stage
library, then use `MobileWorker.xcconfig`:

```sh
bash ios/build-enrollment.sh iphonesimulator
build=$(mktemp -d)
xcodebuild -project ios/MeshWorker.xcodeproj -scheme MeshWorker \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath "$build" \
  -xcconfig ios/MobileWorker.xcconfig ARCHS=arm64 CODE_SIGNING_ALLOWED=NO \
  PRODUCT_BUNDLE_IDENTIFIER=local.ankur.MeshWorker.EnrollmentTest build
python3 ios/tests/check-simulator-enrollment.py \
  "$build/Build/Products/Debug-iphonesimulator/MeshWorker.app"
```

In the app, enter the trusted cluster ID and import an unused LAN invite.
Submit the join request, approve it in the owner's Members page, then
refresh approval in the app. The bridge uses the same pinned HTTPS and
certificate installation code as the desktop client. The app stores the
membership in its own application-support directory and reuses the device
identity on relaunch. Mobile enrollment currently accepts LAN invites and
offers two CPU threads, a 256 MiB weight budget, and a 1 GiB cache budget.

The simulator test uses a temporary owner with private approval on loopback.
It verifies the iOS enrollment and a QUIC status exchange using the issued
peer certificate. On a physical iPhone, build both libraries for `iphoneos`
and sign the app with your development team using `MobileWorker.xcconfig`.
Connect the iPhone and the other workers to the same LAN. The mobile app
currently requires LAN enrollment.

### Serve an assigned middle stage

After approving the iPhone, use **Share worker ID** in the app to get its
device fingerprint. On the owner, use the catalog model alias and the
manifest for a compatible GGUF middle stage. Host that specific GGUF
at a direct HTTPS URL that the iPhone trusts and can reach.
For a private HTTPS server, pass `-source-ca` with its DER CA certificate.
The CA is signed into the assignment and applies only to that download.

```sh
mesh cluster sign-mobile-stage -dir "$cluster_dir" -model-id "$model_id" \
  -device "$worker_id" -manifest "$stage_manifest" -source "$stage_url" \
  > stage.assignment.json
```

Transfer the JSON to the iPhone and tap **Import signed assignment…**.
The assignment is valid for 15 minutes. **Start serving** downloads and
verifies the assigned GGUF, then advertises it via Mesh discovery. **Stop
serving** and backgrounding the app withdraw it. Returning to the app
requires tapping **Start serving** again. The app uses temporary stage
files and downloads the stage again when restarted.

On iOS 26 or later, **Start background job** authorizes one inference
request for up to two minutes, including stage preparation. Wait for the
worker to say it is ready, then the requester can route a request to it.
The job can continue when you leave the app. After its first reservation,
the worker stops accepting further requests. Completion, cancellation or
expiry withdraws the stage. **Stop background job** cancels the job from
Mesh Worker. iOS can also cancel it from the system progress indicator.

Serving currently supports compatible middle stages up to 256 MiB and
2,048 context tokens. An iPhone 13 and one Mac on the same LAN matched the
all-desktop output for two synthetic Qwen3 prompts. The Mac hosted the first
and last stages. The iPhone downloaded only the assigned middle-stage GGUF.
Its previously reachable QUIC endpoint stopped responding after the app
left the foreground.

### Simulator route

To test the enrolled middle stage, build both simulator libraries and use
`MobileWorker.xcconfig` with the route fixture app identifier:

```sh
bash ios/build-enrollment.sh iphonesimulator
build=$(mktemp -d)
xcodebuild -project ios/MeshWorker.xcodeproj -scheme MeshWorker \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath "$build" \
  -xcconfig ios/MobileWorker.xcconfig ARCHS=arm64 CODE_SIGNING_ALLOWED=NO \
  PRODUCT_BUNDLE_IDENTIFIER=local.ankur.MeshWorker.RouteTest build
.venv/bin/python ios/tests/check-simulator-route.py \
  "$build/Build/Products/Debug-iphonesimulator/MeshWorker.app" --enrolled
```

Add `--single-request` to check the native one-request lifecycle. The
system-managed background job itself requires a signed physical-device run.

The enrolled fixture uses a temporary private cluster and issues
its signed stage assignment after approval. The test imports the signed JSON
from a fixture file and exercises the same start path as the app button.
It checks that the worker downloads only its assigned GGUF. The Go
stage server runs inside the simulator app and uses its issued certificate
for authenticated QUIC.
The owner locates the assigned rank through enrolled Mesh discovery and
checks that a peer from another cluster cannot read its status. The test then
opens Settings to background Mesh Worker. It checks that discovery no longer
returns the iOS rank and that the previous QUIC endpoint stops answering.
Returning to the same app process leaves the stage stopped. WireGuard
onboarding remains open.
