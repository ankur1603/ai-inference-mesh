"""Verify a Safetensors bundle stage and load it through its runtime adapter."""

from hashlib import sha256

from mlx_lm.utils import load_model

from stage_architectures import stage_adapter_name
from stage_compute import STAGE_ADAPTERS
from stage_layout import read_json, verify_stage


def load_stage(root, rank, size, *, isolated=False):
    manifest, config, stage_dir, runtime = verify_stage(root, rank, size, isolated=isolated)
    adapter_class = STAGE_ADAPTERS[stage_adapter_name(config)]
    # MLX-LM builds the full architecture; trim it before materializing weights.
    model, _ = load_model(stage_dir, lazy=True, strict=False)
    start, end = manifest["start_layer"], manifest["end_layer"]
    adapter = adapter_class(model, start, end, rank, size)
    adapter.verify_and_load_weights(runtime)
    identity = sha256()
    for path in (root / "bundle-manifest.json", stage_dir / "partition.json", stage_dir / "config.json"):
        identity.update(path.read_bytes())
    return adapter, config, stage_dir, start, end, identity.hexdigest()
