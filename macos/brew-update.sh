#!/bin/bash
# Called only by the Homebrew preview. Leave the running worker alone.
set -euo pipefail
export PATH=/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin
export HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK=1
export GIT_TERMINAL_PROMPT=0
brew=/opt/homebrew/bin/brew
cask=ankur1603/tap/ai-inference-mesh
app=/Applications/Mesh.app
# Avoid touching a different copy of the app or installing a missing cask.
[[ "$1" == "$app" && -x "$brew" ]]
before=$("$brew" list --cask --versions ai-inference-mesh)
[[ -n "$before" ]]
# Refresh just our trusted tap. A global brew update can migrate unrelated packages.
tap=$("$brew" --repository ankur1603/tap)
[[ -d "$tap/.git" && "$(git -C "$tap" branch --show-current)" == main ]]
[[ -z "$(git -C "$tap" status --porcelain)" ]]
git -C "$tap" pull --quiet --ff-only --no-rebase origin main
# A named outdated cask returns status 1 along with its name.
outdated=$("$brew" outdated --quiet --cask ai-inference-mesh) || {
    [[ $? == 1 && -n "$outdated" ]] || exit 1
}
[[ -n "$outdated" ]] || exit 0
# Homebrew can fail during unrelated post-upgrade maintenance after it
# has already replaced the app. Check the receipt and bundle in either case.
result=0
echo 'Mesh: Installing Homebrew update'
"$brew" upgrade --cask "$cask" || result=$?
after=$("$brew" list --cask --versions ai-inference-mesh)
[[ -n "$after" && "$before" != "$after" && -x "$app/Contents/MacOS/Mesh" ]]
if [[ "$result" != 0 ]]; then
    "$brew" outdated --quiet --cask ai-inference-mesh
    echo "Mesh updated. Homebrew also reported status $result. See the preceding log." >&2
fi
# A distinct success status lets the menu show that a relaunch is pending.
exit 10
