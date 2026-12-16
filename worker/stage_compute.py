"""Stage adapter for dense causal decoders with a full-attention KV cache."""

import mlx.core as mx
from mlx.utils import tree_flatten
from mlx_lm.models.base import create_attention_mask
from mlx_lm.models.cache import KVCache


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
