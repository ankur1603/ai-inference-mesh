"""Load one Qwen3 Safetensors stage from a model-partitioner bundle."""

from hashlib import file_digest, sha256
import json

import mlx.core as mx
from mlx.utils import tree_flatten
from mlx_lm.utils import load_model


def read_json(path):
    return json.loads(path.read_text())


def load_stage(root, rank, size, *, isolated=False):
    bundle = read_json(root / "bundle-manifest.json")
    if bundle.get("format", "safetensors") != "safetensors":
        raise ValueError("staged MLX requires a Safetensors bundle")
    stages = bundle["stages"]
    if size != bundle["stage_count"] or len(stages) != size:
        raise ValueError("worker count does not match the bundle")
    boundary = 0
    for index, stage in enumerate(stages):
        if stage["stage"] != index or stage["start_layer"] != boundary or stage["end_layer"] <= boundary:
            raise ValueError("stage layer ranges must form one ordered, contiguous route")
        boundary = stage["end_layer"]
    if boundary != bundle["layer_count"]:
        raise ValueError("stage layer ranges do not cover the model")

    stage_dir = root / f"stage-{rank:03d}"
    manifest = read_json(stage_dir / "partition.json")
    for key in ("stage", "start_layer", "end_layer", "role"):
        if manifest[key] != stages[rank][key]:
            raise ValueError(f"stage {rank} {key} does not match the bundle")
    if manifest["stage_count"] != size:
        raise ValueError("stage manifest has an incompatible stage count")

    config = read_json(stage_dir / "config.json")
    if config.get("model_type") != "qwen3" or "model_file" in config:
        raise ValueError("the stage worker requires a built-in Qwen3 MLX model")
    if config["num_hidden_layers"] != boundary:
        raise ValueError("model config has an incompatible layer count")
    for index in range(size):
        if not isolated and index != rank and read_json(root / f"stage-{index:03d}" / "config.json") != config:
            raise ValueError("all stages must use the same MLX model config")

    runtime = read_json(stage_dir / "runtime.safetensors.index.json")["weight_map"]
    if set(runtime) != set(manifest["runtime_tensor_names"]):
        raise ValueError("runtime index does not match the stage manifest")
    weight_paths = {path.name: path for path in stage_dir.glob("model*.safetensors")}
    if not weight_paths or set(weight_paths) != set(runtime.values()):
        raise ValueError("MLX shard files do not match the runtime index")
    files = {item["name"]: item for item in manifest["files"]}
    for name, path in weight_paths.items():
        record = files[name]
        if path.resolve().parent != stage_dir or path.stat().st_size != record["bytes"]:
            raise ValueError(f"invalid runtime shard: {name}")
        with path.open("rb") as stream:
            if file_digest(stream, "sha256").hexdigest() != record["sha256"]:
                raise ValueError(f"runtime shard checksum mismatch: {name}")

    # MLX-LM builds the full architecture; trim it before materializing weights.
    model, _ = load_model(stage_dir, lazy=True, strict=False)
    backbone = model.model
    start, end = manifest["start_layer"], manifest["end_layer"]
    backbone.layers = backbone.layers[start:end]
    last = rank == size - 1
    if rank != 0 and not (last and model.args.tie_word_embeddings):
        backbone.embed_tokens = None
    if not last:
        backbone.norm = None
        if hasattr(model, "lm_head"):
            model.lm_head = None

    # The loader uses partial weights. Check that every parameter still used by
    # this stage belongs to its runtime allowlist, before forcing materialization.
    parameters = dict(tree_flatten(model.parameters()))
    expected_names = set()
    for name in parameters:
        if name.startswith("model.layers."):
            prefix, local, suffix = name.split(".", 3)[1:]
            name = f"model.{prefix}.{int(local) + start}.{suffix}"
        expected_names.add(name)
    if expected_names != set(runtime):
        raise ValueError(f"stage {rank} parameters do not match its runtime tensors")

    mx.eval(model.parameters())
    identity = sha256()
    for path in (root / "bundle-manifest.json", stage_dir / "partition.json", stage_dir / "config.json"):
        identity.update(path.read_bytes())
    return model, config, stage_dir, start, end, identity.hexdigest()
