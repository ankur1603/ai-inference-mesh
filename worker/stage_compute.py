"""Stage adapter for dense causal decoders with a full-attention KV cache."""

import mlx.core as mx
from mlx.utils import tree_flatten
from mlx_lm.models.base import create_attention_mask
from mlx_lm.models.cache import ArraysCache, KVCache


class DenseCausalStage:
    cache_type = KVCache

    def __init__(self, model, start, end, rank, size):
        self.model = model
        self.backbone = model.model
        self.backbone.layers = self.backbone.layers[start:end]
        self.start = start
        self.last = rank == size - 1
        if rank != 0 and not (self.last and model.args.tie_word_embeddings):
            self.backbone.embed_tokens = None
        if not self.last:
            self.backbone.norm = None
            if hasattr(model, "lm_head"):
                model.lm_head = None
        self.layer_count = len(self.backbone.layers)
        self.dtype = self.backbone.layers[0].input_layernorm.weight.dtype
        self.vocab_size = model.args.vocab_size

    def verify_and_load_weights(self, runtime):
        # Loaded layers use local indexes. The bundle records original layer indexes.
        parameters = self.model.parameters()
        expected = set()
        for name, _ in tree_flatten(parameters):
            if name.startswith("model.layers."):
                _, _, layer, suffix = name.split(".", 3)
                name = f"model.layers.{int(layer) + self.start}.{suffix}"
            expected.add(name)
        if expected != set(runtime):
            raise ValueError("stage parameters do not match its runtime tensors")
        mx.eval(parameters)

    def new_caches(self):
        return [self.cache_type() for _ in range(self.layer_count)]

    def validate_restored_cache(self, index, cache, position):
        if type(cache) is not KVCache or cache.offset != position:
            raise ValueError("incompatible attention cache")

    def embed(self, tokens):
        return self.backbone.embed_tokens(mx.array([tokens], dtype=mx.uint32))

    def forward(self, hidden, caches):
        mask = create_attention_mask(hidden, caches[0])
        for layer, cache in zip(self.backbone.layers, caches, strict=True):
            hidden = layer(hidden, mask, cache)
        return hidden

    def sample(self, hidden, sampler):
        hidden = self.backbone.norm(hidden[:, -1:, :])
        if self.model.args.tie_word_embeddings:
            logits = self.backbone.embed_tokens.as_linear(hidden)
        else:
            logits = self.model.lm_head(hidden)
        logits = logits[:, -1, :]
        return int(sampler(logits - mx.logsumexp(logits, keepdims=True)).item())


STAGE_ADAPTERS = {"dense_causal": DenseCausalStage}


class HybridTextStage(DenseCausalStage):
    """Qwen3.5 text stages, gated separately from dense worker placement."""

    def new_caches(self):
        # MLX-LM chooses ArraysCache for recurrent layers and KVCache for attention.
        caches = self.model.make_cache()
        for cache in caches:
            if isinstance(cache, ArraysCache):
                # MLX-LM tracks padding but no token offset on recurrent layers.
                cache.offset = 0
        return caches

    def validate_restored_cache(self, index, cache, position):
        layer = self.backbone.layers[index]
        if not layer.is_linear:
            super().validate_restored_cache(index, cache, position)
            args = self.model.args
            shape = (1, args.num_key_value_heads, position, args.head_dim)
            if any(value.shape != shape for value in cache.state):
                raise ValueError("incompatible hybrid attention state")
            return
        attn = layer.linear_attn
        shapes = [(1, attn.conv_kernel_size - 1, attn.conv_dim),
                  (1, attn.num_v_heads, attn.head_v_dim, attn.head_k_dim)]
        if (type(cache) is not ArraysCache or len(cache.state) != 2
                or [value.shape for value in cache.state] != shapes
                or cache.state[1].dtype != mx.float32):
            raise ValueError("incompatible recurrent state")
        cache.offset = position

    def forward(self, hidden, caches):
        from mlx_lm.models.base import create_ssm_mask

        # A slice can contain just one attention kind. The full model's mask
        # indexes refer to global layers and cannot be used on a local slice.
        masks = {}
        for layer, cache in zip(self.backbone.layers, caches, strict=True):
            if layer.is_linear not in masks:
                make_mask = create_ssm_mask if layer.is_linear else create_attention_mask
                masks[layer.is_linear] = make_mask(hidden, cache)
            hidden = layer(hidden, mask=masks[layer.is_linear], cache=cache)
            if layer.is_linear:
                cache.offset += hidden.shape[1]
        return hidden
