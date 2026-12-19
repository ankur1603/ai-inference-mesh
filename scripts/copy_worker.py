"""Stage the current Python worker sources in a fresh package directory."""
from pathlib import Path
import shutil
import sys

WORKER_DIR = Path(__file__).resolve().parents[1] / "worker"


def copy_worker(destination: Path) -> None:
    destination.mkdir()
    for path in WORKER_DIR.glob("*.py"):
        if not path.name.startswith("test_") and path.name != "vllm_stage_worker.py":
            shutil.copy2(path, destination / path.name)


if __name__ == "__main__":
    copy_worker(Path(sys.argv[1]))
