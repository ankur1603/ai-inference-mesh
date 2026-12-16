"""Data locations shared by the cluster launcher and uninstaller."""

import os
from pathlib import Path
import sys


def data_root():
    if configured := os.environ.get("MESH_DATA_DIR"):
        return Path(configured).expanduser().absolute()
    home = Path.home()
    if sys.platform == "darwin":
        return home / "Library/Application Support/AI Inference Mesh"
    if os.name == "nt":
        return Path(os.environ.get("LOCALAPPDATA") or home / "AppData/Local") / "AI Inference Mesh"
    return Path(os.environ.get("XDG_DATA_HOME") or home / ".local/share") / "ai-inference-mesh"
