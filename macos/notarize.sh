#!/bin/bash
# Run only on an ephemeral GitHub-hosted macOS runner.
set -euo pipefail
app=$1
: "${RUNNER_TEMP:?}" "${MAC_CERT_P12_BASE64:?}" "${MAC_CERT_PASSWORD:?}"
: "${APPLE_ID:?}" "${APPLE_TEAM_ID:?}" "${APPLE_APP_PASSWORD:?}"
dir=$(mktemp -d "$RUNNER_TEMP/mesh-sign.XXXXXXXX")
keychain="$dir/mesh.keychain-db"
password=$(openssl rand -hex 32)
trap 'security delete-keychain "$keychain" || true; rm -f "$dir/cert.p12"' EXIT
security create-keychain -p "$password" "$keychain"
security set-keychain-settings -lut 3600 "$keychain"
security unlock-keychain -p "$password" "$keychain"
printf %s "$MAC_CERT_P12_BASE64" | base64 -D > "$dir/cert.p12"
security import "$dir/cert.p12" -P "$MAC_CERT_PASSWORD" -k "$keychain" -T /usr/bin/codesign
unset MAC_CERT_PASSWORD MAC_CERT_P12_BASE64
security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$password" "$keychain" >/dev/null
security list-keychains -d user -s "$keychain"
identity=$(security find-identity -v -p codesigning "$keychain" | awk -F'"' '/Developer ID Application:/ {print $2;exit}')
[[ "$identity" == "Developer ID Application: "*"($APPLE_TEAM_ID)" ]] || exit 1
python3 macos/sign.py "$app" "$identity"
ditto -c -k --keepParent "$app" "$dir/submission.zip"
xcrun notarytool submit "$dir/submission.zip" --apple-id "$APPLE_ID" --team-id "$APPLE_TEAM_ID" \
  --password "$APPLE_APP_PASSWORD" --wait --output-format json > "$dir/result.json"
python3 - "$dir/result.json" <<'PY'
import json, sys
result = json.load(open(sys.argv[1]))
print(result["id"], result["status"])
if result["status"] != "Accepted":
    sys.exit("Apple did not accept the submission")
PY
xcrun stapler staple "$app"
xcrun stapler validate "$app"
spctl --assess --type execute --verbose "$app"
