## Mesh for Apple silicon on macOS 26 or later

This preview includes the MLX runtime and WireGuard companion. It has no Apple Developer ID signature or notarization. Gatekeeper may prevent launch. The local portal opens without a password. Anyone with access to the local machine can administer it.

Review the [Mesh personal-use license](https://github.com/ankur1603/ai-inference-mesh/blob/main/internal/meshterms/personal-use-license.md) and [acceptable use policy](https://github.com/ankur1603/ai-inference-mesh/blob/main/internal/meshterms/acceptable-use.md) before joining a cluster.

Quit earlier copies of Mesh before installation. Keep the existing Mesh data folder.

```sh
brew tap ankur1603/tap
brew install --cask ankur1603/tap/ai-inference-mesh
open /Applications/Mesh.app
```

If Homebrew requests trust, review the [cask](https://github.com/ankur1603/homebrew-tap/blob/main/Casks/ai-inference-mesh.rb) first. Use `brew trust --cask ankur1603/tap/ai-inference-mesh` if required.

The menu-bar app checks daily while running from the default Homebrew installation in /Applications. It fast-forwards the clean Mesh tap checkout and uses Homebrew to upgrade only this cask. Quit and reopen Mesh to load an installed update. Turn off **Update Daily with Homebrew** to manage updates manually. **Launch at Login** is a separate option.

After installation, open **Mesh → Open Dashboard**. Existing members can import a current signed invite under **Refresh connection settings**. A private mesh still requires approval.
