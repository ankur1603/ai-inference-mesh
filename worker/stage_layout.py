"""Validate a stage bundle independently of the inference runtime."""

from hashlib import file_digest
import json

from stage_architectures import stage_adapter_name


def read_json(path):
    return json.loads(path.read_text())


def verify_stage(root, rank, size, *, isolated=False, allow_hybrid=False):
    bundle = read_json(root / "bundle-manifest.json")
    if bundle.get("format", "safetensors") != "safetensors":
        raise ValueError("staged inference requires a Safetensors bundle")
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
    adapter = stage_adapter_name(config, allow_hybrid=allow_hybrid)
    text = config.get("text_config", config) if adapter == "hybrid_text" else config
    if text["num_hidden_layers"] != boundary:
        raise ValueError("model config has an incompatible layer count")
    for index in range(size):
        if not isolated and index != rank and read_json(root / f"stage-{index:03d}" / "config.json") != config:
            raise ValueError("all stages must use the same model config")

    runtime = read_json(stage_dir / "runtime.safetensors.index.json")["weight_map"]
    if set(runtime) != set(manifest["runtime_tensor_names"]):
        raise ValueError("runtime index does not match the stage manifest")
    weight_paths = {path.name: path for path in stage_dir.glob("model*.safetensors")}
    if not weight_paths or set(weight_paths) != set(runtime.values()):
        raise ValueError("stage shard files do not match the runtime index")
    files = {item["name"]: item for item in manifest["files"]}
    for name, path in weight_paths.items():
        record = files[name]
        if path.resolve().parent != stage_dir or path.stat().st_size != record["bytes"]:
            raise ValueError(f"invalid runtime shard: {name}")
        with path.open("rb") as stream:
            if file_digest(stream, "sha256").hexdigest() != record["sha256"]:
                raise ValueError(f"runtime shard checksum mismatch: {name}")
    return manifest, config, stage_dir, runtime
