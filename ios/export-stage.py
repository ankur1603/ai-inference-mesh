#!/usr/bin/env python3
"""Export an approved Qwen3 middle stage to the mobile runtime's GGUF format."""
import argparse
import os
from pathlib import Path
import sys
from tempfile import TemporaryDirectory

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "worker"))

from llama_stage_weights import write_stage_gguf
from stage_layout import read_json, verify_stage


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bundle", type=Path)
    parser.add_argument("--rank", type=int, required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()

    root = args.bundle.resolve(strict=True)
    size = read_json(root / "bundle-manifest.json")["stage_count"]
    if not 0 < args.rank < size - 1 or args.out.suffix != ".gguf":
        parser.error("choose a middle rank and an output path ending in .gguf")
    manifest, config, directory, index = verify_stage(root, args.rank, size, isolated=True)
    target = args.out.absolute()
    with TemporaryDirectory(dir=target.parent) as work:
        output = Path(work) / "stage.gguf"
        write_stage_gguf(output, directory, index, config, manifest["start_layer"], manifest["end_layer"])
        os.link(output, target)
    print(target)


if __name__ == "__main__":
    main()
