"""Stage the prebuilt runtime dependencies only. The app and portal build locally."""
from pathlib import Path
import shutil
import sys

runtime, wheels, dest = map(Path, sys.argv[1:])
dest.mkdir()
for name in ("mesh-runtime.json", "mesh-vpn"):
    shutil.copy2(runtime / name, dest / name)

def exclude(directory, names):
    skip = {"__pycache__", ".DS_Store"}
    if Path(directory).name == "site-packages":
        skip.update({"bin", "mlx", "mlx-0.32.1.dist-info", "mlx_metal-0.32.1.dist-info"})
    return skip

shutil.copytree(runtime / "python", dest / "python", ignore=exclude)
site = dest / "python/lib/python3.11/site-packages"
for name in ("mlx", "mlx-0.32.1.dist-info", "mlx_metal-0.32.1.dist-info"):
    if name.endswith(".dist-info") and "macosx_14_0_arm64" not in (wheels / name / "WHEEL").read_text():
        raise ValueError("Expected macOS 14 MLX wheels")
    shutil.copytree(wheels / name, site / name, ignore=exclude)
