"""Verify a Safetensors bundle stage and load it through its runtime adapter."""

from hashlib import sha256

from mlx_lm.utils import load_model

from stage_architectures import stage_adapter_name
from stage_compute import HybridTextStage, STAGE_ADAPTERS
from stage_layout import read_json, verify_stage


def load_stage(root, rank, size, *, isolated=False, allow_hybrid=False):
    manifest, config, stage_dir, runtime = verify_stage(
        root, rank, size, isolated=isolated, allow_hybrid=allow_hybrid
    )
    kind = stage_adapter_name(config, allow_hybrid=allow_hybrid)
    # MLX-LM builds the full architecture; trim it before materializing weights.
    model, _ = load_model(stage_dir, lazy=True, strict=False)
    start, end = manifest["start_layer"], manifest["end_layer"]
    if kind == "hybrid_text":
        config = config.get("text_config", config)
        model = model.language_model
        adapter_class = HybridTextStage
        # Converted text checkpoints can include the wrapper module prefix.
        names = [name.removeprefix("language_model.") for name in runtime]
        if len(set(names)) != len(names):
            raise ValueError("ambiguous hybrid tensor aliases")
        runtime = names
    else:
        adapter_class = STAGE_ADAPTERS[kind]
    adapter = adapter_class(model, start, end, rank, size)
    adapter.verify_and_load_weights(runtime)
    identity = sha256()
    for path in (root / "bundle-manifest.json", stage_dir / "partition.json", stage_dir / "config.json"):
        identity.update(path.read_bytes())
    return adapter, config, stage_dir, start, end, identity.hexdigest()
