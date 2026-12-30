#!/bin/bash
# Create the stable release archive using the current user's signing keychain.
set -euo pipefail
app=${1:?path to the built Mesh.app}
output=${2:?directory for signed release artifacts}
identity=${3:?Developer ID Application signing identity}
profile=${4:?notarytool keychain profile}
script_dir="$(cd "$(dirname "$0")" && pwd)"

if [[ "$(basename "$app")" != Mesh.app || "$identity" != "Developer ID Application: "* ]] ||
   [[ "$(/usr/libexec/PlistBuddy -c 'Print :MeshHomebrewCask' "$app/Contents/Info.plist")" != true ]]; then
    echo "Pass a stable Mesh.app from the cask build and a Developer ID Application identity." >&2
    exit 1
fi
if [[ -e "$output" || -L "$output" ]]; then
    echo "Use a new output directory so release artifacts cannot be mixed or overwritten." >&2
    exit 1
fi
if ! /usr/bin/security find-identity -v -p codesigning | /usr/bin/grep -F -- "$identity" >/dev/null; then
    echo "Install the Developer ID Application certificate and its private key in your login keychain." >&2
    exit 1
fi

mkdir -p "$(dirname "$output")"
work="$(mktemp -d "$(dirname "$output")/.mesh-notary.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
/usr/bin/ditto "$app" "$work/Mesh.app"
/usr/bin/python3 "$script_dir/sign.py" "$work/Mesh.app" "$identity"
/usr/bin/python3 "$script_dir/smoke.py" "$work/Mesh.app" --require-wireguard --require-mlx
/usr/bin/ditto -c -k --keepParent "$work/Mesh.app" "$work/submission.zip"
# Print the submission ID and status for diagnosing an unsuccessful submission.
xcrun notarytool submit "$work/submission.zip" --keychain-profile "$profile" --wait --output-format json \
    | tee "$work/submission.json"
/usr/bin/python3 - "$work/submission.json" <<'PY'
import json
from pathlib import Path
import sys

result = json.loads(Path(sys.argv[1]).read_text())
if result.get("status") != "Accepted":
    raise SystemExit("Apple did not accept the submission. Use notarytool log with the submission ID.")
PY
xcrun stapler staple "$work/Mesh.app"
xcrun stapler validate "$work/Mesh.app"
/usr/bin/codesign --verify --deep --strict "$work/Mesh.app"
/usr/sbin/spctl --assess --type execute --verbose=4 "$work/Mesh.app"
(
    cd "$work"
    /usr/bin/ditto -c -k --keepParent Mesh.app Mesh.app.zip
    /usr/bin/shasum -a 256 Mesh.app.zip > SHA256SUMS
)
mkdir "$output"
mv "$work/Mesh.app.zip" "$work/SHA256SUMS" "$work/submission.json" "$output/"
