#!/usr/bin/env python3
"""Export an approved Qwen3 middle stage to the mobile runtime's GGUF format."""
import argparse
import json
from hashlib import file_digest, sha256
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
    bundle_path = root / "bundle-manifest.json"
    bundle = read_json(bundle_path)
    size = bundle["stage_count"]
    if not 0 < args.rank < size - 1 or args.out.suffix != ".gguf":
        parser.error("choose a middle rank and an output path ending in .gguf")
    manifest, config, directory, index = verify_stage(root, args.rank, size, isolated=True)
    target = args.out.absolute()
    manifest_path = target.with_suffix(".mesh-stage.json")
    with TemporaryDirectory(dir=target.parent) as work:
        output = Path(work) / "stage.gguf"
        write_stage_gguf(output, directory, index, config, manifest["start_layer"], manifest["end_layer"])
        with output.open("rb") as stream:
            digest = file_digest(stream, "sha256").hexdigest()
        metadata = {
            "version": 1,
            "name": target.name,
            "bytes": output.stat().st_size,
            "sha256": digest,
            "bundle": sha256(bundle_path.read_bytes()).hexdigest(),
            "config": sha256((directory / "config.json").read_bytes()).hexdigest(),
            "rank": args.rank,
            "stages": size,
            "start": manifest["start_layer"],
            "end": manifest["end_layer"],
            "layers": bundle["layer_count"],
            "hidden": config["hidden_size"],
            "context_limit": min(512, config["max_position_embeddings"]),
        }
        sidecar = Path(work) / "stage.json"
        sidecar.write_text(json.dumps(metadata, indent=2) + "\n", encoding="utf-8")
        os.link(output, target)
        try:
            os.link(sidecar, manifest_path)
        except OSError:
            target.unlink()
            raise
    print(target)
    print(manifest_path)


if __name__ == "__main__":
    main()
