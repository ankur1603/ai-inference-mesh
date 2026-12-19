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

## Homebrew cask

Use Python 3.11+ to generate a cask for the shared homebrew-tap tap. Supply
the exact release ZIP containing Mesh.app at its root. Use a signed, notarized
build approved for the target machines and a versioned URL accessible to them.
The generator hashes the local archive and does not publish anything.

```sh
python3 macos/make_cask.py /path/to/Mesh.app.zip /path/to/homebrew-tap \
  --version 0.1.0-preview.1 --url https://example.org/releases/0.1.0-preview.1/Mesh.app.zip
```

Omit --url for local testing only. This embeds an absolute file URL.
After publishing the generated Casks/ai-inference-mesh.rb in the tap, review the cask before trusting it.

```sh
brew tap ankur1603/tap
brew trust --cask ankur1603/tap/ai-inference-mesh
brew install --cask ankur1603/tap/ai-inference-mesh
```

Use the trust command on Homebrew versions that require it. Open Mesh.app
and choose Launch at Login. Homebrew installation does not enable login startup.

## Signed release workflow

Pull requests and manual runs of **Mesh macOS** build the application and test
the bundled portal with 8086 occupied. They do not publish releases.
For a release, configure the GitHub environment `macos-release` with reviewers
and restrict it to protected tags matching `mesh-macos-v*`. Set these secrets
in that environment, never in the repository files.

- `MAC_CERT_P12_BASE64` holds a base64-encoded Developer ID Application
  certificate and private key exported as a password-protected P12.
- `MAC_CERT_PASSWORD` unlocks the P12.
- `APPLE_ID`, `APPLE_TEAM_ID` and `APPLE_APP_PASSWORD` are the Apple account,
  team identifier and app-specific password for notarytool.
- `TAP_TOKEN` is a fine-grained token with Contents read/write access to
  `ankur1603/homebrew-tap` only.

After merging and testing, push a new version tag such as `mesh-macos-v0.1.0`
at the reviewed commit. This submits a signed build to Apple, staples an
accepted ticket, checks Gatekeeper, repeats the runtime tests, publishes a
release and updates the cask. Only run notarize.sh on disposable CI runners,
as it sets the user keychain search list. If only the tap update fails, use
the exact published ZIP and URL with make_cask.py instead of rebuilding.
