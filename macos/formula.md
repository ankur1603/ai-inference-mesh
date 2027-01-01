# Mesh from Homebrew source

Use an Apple silicon Mac with macOS 14 or later, a current Homebrew installation
and Apple Command Line Tools with Swift. Quit any previous Mesh app before
starting this one. Keep your existing Mesh data directory. If your old app
has Launch at Login enabled, turn it off before switching to the new copy.

Review the [Mesh personal-use license](../internal/meshterms/personal-use-license.md) and [acceptable use policy](../internal/meshterms/acceptable-use.md) before joining a cluster.

```sh
brew tap ankur1603/tap
brew update
brew trust --formula ankur1603/tap/mesh-local
brew install --formula ankur1603/tap/mesh-local
mesh-local
```

Review the [formula](https://github.com/ankur1603/homebrew-tap/blob/main/Formula/mesh-local.rb)
before trusting it. Older Homebrew versions without a trust command can skip that step.
The formula builds the Swift menu app and Go portal locally using vendored
Go modules. The hash-pinned Apple silicon dependency archive includes portable
Python, macOS 14 MLX wheels and the compiled WireGuard companion. This is a
preview without Apple Developer ID signing or notarization.

Use the menu bar icon to **Open Dashboard**, configure **Launch at Login**,
and manage **Automatically Update with Homebrew**. When enabled, Mesh checks
the tap roughly once an hour while the app is open and the Mac is awake.
After installing an update, Mesh stops its portal and opens the new version.
Inference can pause briefly while the portal and its stages restart.
The app lives under `/opt/homebrew/opt/mesh-local/libexec/Mesh.app`.
Opening the old copy under /Applications still starts the cask. The enrollment
and settings pages use loopback and open without a password by default.

To upgrade manually, run `brew update` and then
`brew upgrade --formula ankur1603/tap/mesh-local`. To test the installed
package, run `brew test ankur1603/tap/mesh-local`. The formula and the old
cask have different package names. Uninstalling the old cask is optional.

## Reset & Recovery

Open the Mesh menu and choose **Reset & Recovery**, or run one command below.
Each command opens a confirmation dialog. The shell returns before you confirm.
Wait for the dashboard to reopen before quitting or reinstalling Mesh.

| Command | Effect on this Mac |
| --- | --- |
| `mesh-local reset --layers` | Clear stage and model caches in active profiles. Running workers can download them again after restart. |
| `mesh-local reset --leave` | Remove the joined profile, including its credentials and downloads. The owner profile remains. |
| `mesh-local reset --all` | Remove both active profiles, the device admin token and app preferences. Type `RESET` to confirm. |

Factory reset can permanently destroy the owner's cluster authority. Use it on a test
worker to return to onboarding. Remote records, separate model libraries, backups,
logs, login items and unrelated VPN settings remain.

Factory reset lists registered Mesh WireGuard services for **all users of this Mac**.
After you confirm, macOS requests administrator approval to stop and remove those
services, including their system keys and configurations. Canceling authorization
keeps your active profiles. If cleanup fails, check the remaining services before
retrying because some tunnels may already have stopped or been removed.
Clearing layers, leaving a profile and upgrading do not uninstall system services.

Recovery uses the default macOS
data directory. Stop standalone workers and legacy login agents first.

For a clean application reinstall as well, complete factory reset, quit Mesh,
then run `brew reinstall --formula ankur1603/tap/mesh-local` and `mesh-local`.
Normal Homebrew upgrades and uninstall preserve profiles. Automatic updates
default to enabled after factory reset.

The menu shows the running version and flags pending upgrades. Run `mesh-local --version` to see the installed version.

## Public mesh discovery

Set the tenant directory URL once in [the device’s public discovery configuration](../docs/public-discovery.md#run-the-directory). The Homebrew app reuses it when launched after an upgrade.

## Search the web in chat

To enable **Search the web** in local Mesh chat, quit Mesh and start its Homebrew app executable from a terminal with `BRAVE_SEARCH_API_KEY` set in the environment. Use a [Brave Search API key with LLM Context access](https://api-dashboard.search.brave.com/documentation/quickstart).

```sh
/opt/homebrew/opt/mesh-local/libexec/Mesh.app/Contents/MacOS/Mesh
```

Turn on **Search the web** for a message and enter a separate query. Brave receives the query. Mesh sends up to three source excerpts with the message to the selected model and links the sources in the reply. Leave the key unset when starting Mesh to disable search on that device.

## WireGuard grant renewal

Approve the macOS administrator prompt when Mesh first installs the background
tunnel. While the tunnel service is running, the same macOS user can apply
renewed grants through the service without another prompt. Mesh validates the
signed grant for the existing device and tunnel address. Renewal keeps the
interface running.

An older installed service needs one administrator-approved upgrade to enable
this feature. The operator can set the permitted local user when running
`mesh-vpn service upgrade -name SERVICE_NAME -renewal-uid "$(id -u)"` with
administrator privileges. Schedule this upgrade between requests because it
reloads the service. Stopped and legacy services retain the administrator
recovery path.
