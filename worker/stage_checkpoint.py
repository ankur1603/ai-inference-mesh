"""Store and restore a stage's MLX-LM cache in a request-owned directory."""

from mlx_lm.models.cache import ArraysCache, load_prompt_cache, save_prompt_cache


def save_checkpoint(path, caches, identity, position, first_token, sampler_seed):
    if any(cache.offset != position for cache in caches):
        raise ValueError("cache has not reached the checkpoint position")
    metadata = {
        "identity": identity,
        "position": str(position),
        "first_token": str(first_token),
    }
    for index, cache in enumerate(caches):
        if isinstance(cache, ArraysCache):
            metadata[f"recurrent_position_{index}"] = str(cache.offset)
    if sampler_seed is not None:
        metadata["sampler_seed"] = str(sampler_seed)
    temporary = path.with_suffix(".partial.safetensors")
    save_prompt_cache(str(temporary), caches, metadata=metadata)
    temporary.replace(path)


def load_checkpoint(path, identity, position, adapter, restore_sampler):
    caches, metadata = load_prompt_cache(str(path), return_metadata=True)
    if metadata["identity"] != identity or int(metadata["position"]) != position:
        raise ValueError("KV checkpoint does not belong to this stage and prompt position")
    if len(caches) != adapter.layer_count:
        raise ValueError("KV checkpoint has an incompatible cache layout")
    for index, cache in enumerate(caches):
        if isinstance(cache, ArraysCache) and metadata.get(f"recurrent_position_{index}") != str(position):
            raise ValueError("checkpoint has an invalid recurrent position")
        adapter.validate_restored_cache(index, cache, position)
    first_token = int(metadata["first_token"])
    sampler_seed = int(metadata["sampler_seed"]) if restore_sampler else None
    return caches, first_token, sampler_seed
