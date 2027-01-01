"""Sign native components inside-out, then seal the app. Use a Developer ID Application identity."""
from pathlib import Path
import subprocess
import sys

app = Path(sys.argv[1]).resolve(strict=True)
identity = sys.argv[2]
if not identity.startswith("Developer ID Application: "):
    raise SystemExit("Expected a Developer ID Application identity")

# Mach-O and universal binaries include Python extension modules without
# executable permission. Exclude static archives and Metal shader data.
magic = {bytes.fromhex(x) for x in ("cffaedfe", "cefaedfe", "feedfacf", "feedface",
                                    "cafebabe", "cafebabf", "bebafeca", "bfbafeca")}
runtime = app / "Contents/Resources/runtime"
def sign(path):
    subprocess.run(["codesign", "--force", "--options", "runtime", "--timestamp",
                    "--sign", identity, str(path)], check=True)

for path in runtime.rglob("*"):
    if path.is_symlink() or not path.is_file():
        continue
    with path.open("rb") as stream:
        if stream.read(4) not in magic:
            continue
    if "Mach-O" in subprocess.check_output(["file", "-b", path], text=True):
        sign(path)

framework = app / "Contents/Frameworks/Sparkle.framework"
if framework.exists():
    version = framework / "Versions/B"
    for helper in ("XPCServices/Downloader.xpc", "XPCServices/Installer.xpc", "Autoupdate", "Updater.app"):
        sign(version / helper)
    sign(framework)
sign(app)
subprocess.run(["codesign", "--verify", "--deep", "--strict", app], check=True)
