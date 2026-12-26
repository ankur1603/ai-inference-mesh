"""Checkpoint compatibility for the stage runtime, without importing MLX."""


_ADAPTERS = {
    "qwen3": "dense_causal",
    "qwen3_moe": "dense_causal",
    "llama": "dense_causal",
}


def stage_adapter_name(config, *, allow_hybrid=False):
    model_type = config.get("model_type")
    if allow_hybrid and model_type == "qwen3_5" and "model_file" not in config:
        text = config.get("text_config", config)
        if not isinstance(text, dict) or "model_file" in text or text.get("num_experts", 0):
            raise ValueError("hybrid stages require a built-in dense text model")
        count = text.get("num_hidden_layers")
        interval = text.get("full_attention_interval", 4)
        if any(type(v) is not int or v <= 0 for v in
               (count, interval, text.get("hidden_size"), text.get("max_position_embeddings"))):
            raise ValueError("invalid hybrid text dimensions")
        types = text.get("layer_types")
        if types is not None and (not isinstance(types, list) or len(types) != count or any(
            kind != ("full_attention" if (i + 1) % interval == 0 else "linear_attention")
            for i, kind in enumerate(types)
        )):
            raise ValueError("unsupported hybrid layer layout")
        return "hybrid_text"
    if not isinstance(model_type, str) or model_type not in _ADAPTERS or "model_file" in config:
        raise ValueError("Staged inference requires a supported built-in full-attention checkpoint")
    if model_type == "qwen3_moe":
        experts = config.get("num_experts")
        active = config.get("num_experts_per_tok")
        if (type(experts) is not int or not 1 <= experts <= 1024
                or type(active) is not int or not 1 <= active <= experts
                or config.get("decoder_sparse_step") != 1 or config.get("mlp_only_layers")
                or config.get("sliding_window") is not None or config.get("use_sliding_window")
                or config.get("rope_scaling") is not None
                or type(config.get("tie_word_embeddings")) is not bool):
            raise ValueError("Qwen3 MoE stages require an expert block and native full attention in every layer")
    if model_type in ("llama", "qwen3_moe"):
        layer_types = config.get("layer_types")
        if config.get("sliding_window") is not None or (
            layer_types is not None and (
                not isinstance(layer_types, list)
                or len(layer_types) != config.get("num_hidden_layers")
                or any(layer_type != "full_attention" for layer_type in layer_types)
            )
        ):
            raise ValueError(f"The {model_type} stage adapter requires full attention in every layer")
        if type(config.get("tie_word_embeddings")) is not bool:
            raise ValueError(f"The {model_type} checkpoint must declare whether it ties its embedding weights")
    context = config.get("max_position_embeddings")
    if type(context) is not int or context <= 0:
        raise ValueError("The checkpoint must declare a positive max_position_embeddings")
    return _ADAPTERS[model_type]
