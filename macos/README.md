# Mesh for macOS

Mesh.app is a per-user menu-bar app for Apple silicon. It starts the bundled
Go portal on 127.0.0.1:8086. When that port is occupied, the OS assigns a
free loopback port. **Open Dashboard** uses the address reported by the child.
The selected port may change at restart. For scripts, use `mesh portal -print-port`
to read the port on stdout or set a fixed address such as
`mesh portal -listen 127.0.0.1:18086`. An explicit busy address fails.
The fallback does not affect discovery, peer or enrollment ports.
The portal reads the existing device profile under
`~/Library/Application Support/AI Inference Mesh` and runs the bundled MLX worker.
Use **Open Dashboard** for cluster and model status. The menu status only checks
HTTP responsiveness. **Show Logs** reveals `~/Library/Logs/Mesh/portal.log`.

## Build and test

From the repository root on an Apple silicon Mac running macOS 26 with Swift, Go, Python 3.11+
and uv installed, run the following commands.

```sh
macos/build.sh
# Use the full path printed by the build.
python3 macos/smoke.py "/path/to/Mesh.app"
```

Before publishing a release that changes the desktop app, enrollment, or the bundled WireGuard companion, complete the [physical tunnel recovery gate](../docs/tunnel-release-gate.md) on the exact candidate.

The build reuses the versioned worker archive in .mesh-runtime/mac-build.
After changing dependencies, move the cached archive and checksum aside to
rebuild Python. Local builds use ad hoc signing. Distribution requires separate
signing and notarization.

## Install and operate

Copy the app to ~/Applications before opening. Choose **Launch at Login** to
register with macOS using SMAppService. Check System Settings → General →
Login Items & Extensions for approval. The app starts after user sign-in.
**Restart Portal** stops its own subprocess and waits for it to exit before
starting another. **Quit Mesh** stops the managed portal and keeps the login
preference. After an unexpected portal exit, choose **Start Portal**.

If the legacy org.ai-inference-mesh.startup.lan-portal.plist is present under
~/Library/LaunchAgents, the app leaves management to that agent. To migrate,
quit Mesh, unload that agent with launchctl bootout, move the plist outside
LaunchAgents, then reopen Mesh and enable Launch at Login. To roll back,
disable Launch at Login, quit Mesh, restore the saved plist to LaunchAgents,
and bootstrap it in the user's GUI domain. Leave separate VPN jobs unchanged.

## Homebrew preview

See [installation and daily updates](preview-notes.md). The preview uses a
versioned archive and a SHA-256 pin in the public tap. No Developer ID or
notarization is required to build it. macOS can block downloaded builds.
Homebrew handles upgrades for previews, so the cask sets `auto_updates false`
and the app does not start Sparkle. Update results appear in the menu and
`~/Library/Logs/Mesh/homebrew.log`. The first check is due 30 seconds after
launch and subsequent checks run daily while Mesh is open. Installing a new
bundle leaves the data directory and login preference alone. Quit and reopen
the app to use the new version.

Use a clean release checkout with GitHub CLI access to the app and tap.
Build the companion separately with `go build -trimpath -buildvcs=false` and
point `MESH_WIREGUARD_COMPANION` to its executable. Only its binary is bundled.

```sh
python3 macos/test_brew_update.py
go test ./...
# Local checks only
macos/preview.sh 0.1.0-preview.3
# Explicitly publish from the reviewed commit
macos/publish-preview.sh 0.1.0-preview.3
```

Publishing creates a `mesh-preview-v*` tag and a GitHub prerelease. It verifies
the uploaded archive before pushing the generated cask to the tap. If the tap
push fails, compare the released asset against its checksum and regenerate
only the cask with `macos/make_cask.py --preview` from those exact bytes.
A stable cask or Sparkle feed prevents the preview publisher from replacing the cask.

## Stable Homebrew cask

See the [cask installation, migration, and release instructions](cask.md).
Homebrew updates the stable app. The **Mesh macOS** workflow is available
for manual verification of the legacy Sparkle bundle and feed.
