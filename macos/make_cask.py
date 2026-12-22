"""Generate a Homebrew tap from a Mesh release archive or a local test copy."""
import argparse
import hashlib
import json
import plistlib
from pathlib import Path
import re
from urllib.parse import urlsplit
import zipfile

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("archive", type=Path)
parser.add_argument("tap", type=Path)
parser.add_argument("--version", required=True)
parser.add_argument("--preview", action="store_true", help="Publish an explicitly marked Homebrew preview without Sparkle")
parser.add_argument("--url", help="HTTPS release ZIP URL. Omit for a local-only test.")
args = parser.parse_args()
if not re.fullmatch(r"[0-9]+(?:[.][0-9]+){2}(?:-[a-z0-9.]+)?", args.version):
    parser.error("Expected a version like 0.1.0-preview.1")
if args.url:
    u = urlsplit(args.url)
    if (u.scheme != "https" or not u.hostname or u.username or u.query or u.fragment
            or not u.path.endswith(".zip") or "#" in args.url):
        parser.error("Use a fixed HTTPS ZIP URL without credentials, query or fragment")
with zipfile.ZipFile(args.archive) as z:
    for path in ("Info.plist", "MacOS/Mesh", "Resources/runtime/mesh"):
        z.getinfo("Mesh.app/Contents/" + path)
    info = plistlib.loads(z.read("Mesh.app/Contents/Info.plist"))
if info.get("CFBundleShortVersionString") != args.version.split("-")[0]:
    parser.error("Cask version differs from Mesh.app")
updater = bool(info.get("SUPublicEDKey") and info.get("SUFeedURL"))
if args.preview:
    if updater or not info.get("MeshBrewPreview") or not re.fullmatch(r"\d+\.\d+\.\d+-preview\.\d+", args.version):
        parser.error("Expected a Homebrew preview bundle and version")
    if args.url != f"https://github.com/ankur1603/ai-inference-mesh/releases/download/mesh-preview-v{args.version}/Mesh.app.zip":
        parser.error("Expected the matching versioned Mesh preview asset")
elif args.url and not updater:
    parser.error("Public releases require a configured Sparkle updater")
with args.archive.open("rb") as stream:
    digest = hashlib.file_digest(stream, "sha256").hexdigest()
url = args.url or args.archive.resolve().as_uri()
target = args.tap / "Casks" / "ai-inference-mesh.rb"
target.parent.mkdir(parents=True, exist_ok=True)
notice = ("Preview without Apple notarization. Gatekeeper may block launch. "
          "Daily updates use Homebrew while Mesh runs in /Applications." if args.preview else "")
target.write_text(f'''cask "ai-inference-mesh" do
  version "{args.version}"
  sha256 "{digest}"

  url {json.dumps(url)}
  name "Mesh"
  desc "Run distributed inference on a local network"
  homepage "https://github.com/ankur1603/ai-inference-mesh"

  auto_updates {str(updater).lower()}
  depends_on arch: :arm64
  depends_on macos: :tahoe

  app "Mesh.app"

  caveats <<~EOS
    {notice}
    Open Mesh from Applications. Enable Launch at Login in the menu bar if desired.
    Quit any existing Mesh portal before starting the app.
  EOS
end
''')
print(target)
