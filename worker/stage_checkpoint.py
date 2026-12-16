"""Store and restore a stage's MLX-LM cache in a request-owned directory."""

from mlx_lm.models.cache import load_prompt_cache, save_prompt_cache


def save_checkpoint(path, caches, identity, position, first_token, sampler_seed):
    if any(cache.offset != position for cache in caches):
        raise ValueError("cache has not reached the checkpoint position")
    metadata = {
        "identity": identity,
        "position": str(position),
        "first_token": str(first_token),
    }
    if sampler_seed is not None:
        metadata["sampler_seed"] = str(sampler_seed)
    temporary = path.with_suffix(".partial.safetensors")
    save_prompt_cache(str(temporary), caches, metadata=metadata)
    temporary.replace(path)


def load_checkpoint(path, identity, position, layer_count, restore_sampler, *, cache_type):
    caches, metadata = load_prompt_cache(str(path), return_metadata=True)
    if metadata["identity"] != identity or int(metadata["position"]) != position:
        raise ValueError("KV checkpoint does not belong to this stage and prompt position")
    if len(caches) != layer_count or any(
        not isinstance(cache, cache_type) or cache.offset != position for cache in caches
    ):
        raise ValueError("KV checkpoint has an incompatible cache layout")
    first_token = int(metadata["first_token"])
    sampler_seed = int(metadata["sampler_seed"]) if restore_sampler else None
    return caches, first_token, sampler_seed
