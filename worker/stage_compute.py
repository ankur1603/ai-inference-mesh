"""Shared Qwen3 stage computation for local-ring and independent workers."""

import mlx.core as mx
from mlx_lm.models.base import create_attention_mask


def run_layers(backbone, hidden, caches):
    mask = create_attention_mask(hidden, caches[0])
    for layer, cache in zip(backbone.layers, caches, strict=True):
        hidden = layer(hidden, mask, cache)
    return hidden


def sample_token(model, hidden, sampler):
    hidden = model.model.norm(hidden[:, -1:, :])
    if model.args.tie_word_embeddings:
        logits = model.model.embed_tokens.as_linear(hidden)
    else:
        logits = model.lm_head(hidden)
    logits = logits[:, -1, :]
    return int(sampler(logits - mx.logsumexp(logits, keepdims=True)).item())
