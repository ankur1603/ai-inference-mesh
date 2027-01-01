#!/bin/bash
# Publish only on explicit invocation from a clean, reviewed release checkout.
set -euo pipefail
cd "$(dirname "$0")/.."
version=${1:?usage: macos/publish-preview.sh VERSION}
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+-preview\.[0-9]+$ ]]
[[ -z "$(git status --porcelain)" ]] || { echo "Commit release sources before publishing." >&2; exit 1; }
tag="mesh-preview-v$version"
repo=ankur1603/ai-inference-mesh
out="$PWD/.mesh-runtime/preview/$version"
tap=$(mktemp -d)
gh repo clone ankur1603/homebrew-tap "$tap" -- --depth 1
cask=Casks/ai-inference-mesh.rb
[[ ! -e "$tap/updates/mesh.xml" ]] || { echo "Stable updates are active. Use the stable cask release instructions in macos/cask.md." >&2; exit 1; }
if [[ -e "$tap/$cask" ]]; then
    python3 - "$tap/$cask" "$version" <<'PY'
import pathlib, re, sys
match = re.search(r'(?m)^  version "([^"]+)"$', pathlib.Path(sys.argv[1]).read_text())
if not match or not re.fullmatch(r'\d+\.\d+\.\d+-preview\.\d+', match[1]):
    sys.exit("The tap has a stable or unrecognized cask. Use macos/cask.md.")
old = match[1]
def parts(v):
    return tuple(map(int, re.fullmatch(r'(\d+)\.(\d+)\.(\d+)-preview\.(\d+)', v).groups()))
if parts(old) >= parts(sys.argv[2]):
    sys.exit("Choose a newer preview version.")
PY
fi
macos/preview.sh "$version"
cp "$out/tap/$cask" "$tap/$cask"
git -C "$tap" add "$cask"
git -C "$tap" commit -m "Update Mesh to $version"
git push "https://github.com/$repo.git" "HEAD:refs/tags/$tag"
gh release create "$tag" -R "$repo" --verify-tag --prerelease --title "Mesh for macOS $version" \
    --notes-file macos/preview-notes.md "$out/Mesh.app.zip" "$out/Mesh.app.zip.sha256"
gh release download "$tag" -R "$repo" -p Mesh.app.zip -D "$tap"
cmp "$out/Mesh.app.zip" "$tap/Mesh.app.zip"
git -C "$tap" push origin HEAD:main
