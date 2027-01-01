# Install Mesh on macOS

Mesh supports Apple silicon and macOS 14 or later. The stable Homebrew cask
installs the signed and notarized Mesh app in Applications. It bundles the
portal, MLX runtime, Python, and Mesh WireGuard companion. Homebrew installs Bash
and the WireGuard command-line tools. When you enable a managed WireGuard
tunnel, macOS asks for administrator approval to install its background service.

Once `mesh-v0.1.0` is available on the [releases page](https://github.com/ankur1603/ai-inference-mesh/releases),
install Mesh and open it from Applications. The dashboard opens the first time
Mesh starts successfully. Create a mesh or import an invite there. Use the Mesh
menu bar icon to reopen the dashboard, turn on Launch at Login, or check for
Homebrew updates.

```sh
brew tap ankur1603/tap
brew trust --cask ankur1603/tap/ai-inference-mesh
brew install --cask ankur1603/tap/ai-inference-mesh
open -a /Applications/Mesh.app
```

If your Homebrew version has no `brew trust` command, skip that line.

To update from Terminal, quit Mesh first, run the following, and reopen it.

```sh
brew update
brew upgrade --cask ankur1603/tap/ai-inference-mesh
```

## Move from the `mesh-local` preview

1. If you enabled Launch at Login, turn it off from the preview's menu before
   quitting Mesh. Quit any standalone preview portal as well.
2. Install and open the cask using the commands above. If you installed the
   earlier `ai-inference-mesh` preview cask, upgrade it instead.
3. Confirm your saved meshes show up, your tunnel connects, and your existing
   stages are recognized. Re-enable Launch at Login if you use it.
4. Remove the preview formula with
   `brew uninstall --formula ankur1603/tap/mesh-local`.

Both packages use `~/Library/Application Support/AI Inference Mesh` by default.
If you use a custom data location, keep the same `MESH_DATA_DIR` when launching
the cask. For this migration, use **Quit Mesh** to stop the preview.

## Search the web in chat

To enable **Search the web** in local Mesh chat, quit Mesh and launch the cask app from a terminal with `BRAVE_SEARCH_API_KEY` set in the environment. Use a [Brave Search API key with LLM Context access](https://api-dashboard.search.brave.com/documentation/quickstart).

```sh
/Applications/Mesh.app/Contents/MacOS/Mesh
```

Turn on **Search the web** for the message and enter a separate query. Brave receives the query, and the selected model receives your message and up to three source excerpts. Leave the key unset to keep search disabled.

## Release maintainer checklist

Use a clean Apple silicon checkout and record the Mesh source commit, companion
source commit, and runtime archive checksum in the release notes. Use the
matching macOS arm64 companion and portable MLX runtime from a verified build.
Extract the runtime into a staging directory with `python/`,
`mesh-runtime.json`, and the matching executable `mesh-vpn` alongside them.

From the Mesh checkout, with the build dependencies already installed:

```sh
go mod vendor
MACOSX_DEPLOYMENT_TARGET=14.0 \
CGO_CFLAGS='-O2 -g -mmacosx-version-min=14.0' \
CGO_LDFLAGS='-mmacosx-version-min=14.0' \
  bash macos/formula-build.sh /absolute/build/Mesh.app /absolute/staged/runtime 0.1.0 cask
python3 macos/smoke.py /absolute/build/Mesh.app --require-wireguard --require-mlx
```

Sign with a [Developer ID Application certificate](https://developer.apple.com/help/account/certificates/create-developer-id-certificates/)
and its private key in the login keychain. Configure notarization credentials
once using Apple's interactive prompt.

```sh
xcrun notarytool store-credentials mesh-notary
bash macos/notarize-cask.sh /absolute/build/Mesh.app /absolute/release/0.1.0 \
  'Developer ID Application: YOUR NAME (TEAMID)' mesh-notary
```

The signer signs the bundled native runtime and app, submits to Apple, staples
the accepted ticket, verifies Gatekeeper, and writes the final ZIP and checksum.
Generate the tap entry from that exact ZIP. This command rechecks the signature,
ticket, and Gatekeeper verdict on the extracted app.

```sh
python3 macos/make_cask.py /absolute/release/0.1.0/Mesh.app.zip /absolute/homebrew-tap \
  --homebrew --version 0.1.0 \
  --url https://github.com/ankur1603/ai-inference-mesh/releases/download/mesh-v0.1.0/Mesh.app.zip
```

Before publishing, install the signed cask on a clean Apple silicon Mac and test
migration from the preview on another. Verify first launch, joining an
owner-approved mesh, managed WireGuard connectivity and expired-credential
recovery across two networks, and an inference request over a split model.
Exercise the global approvals inbox with two saved meshes on the release
candidate. Try menu-based updates from the earlier cask if it is installed.
Confirm macOS 14 compatibility on a machine running that version.

Merge the tested Mesh and companion commits into their respective main branches.
Create a draft GitHub release from the exact tested Mesh commit under
`mesh-v0.1.0`, upload `Mesh.app.zip` and `SHA256SUMS`, then publish. Verify
the public asset and checksum before pushing the generated cask to the tap's
main branch. Keep the preview formula available for rollback.
