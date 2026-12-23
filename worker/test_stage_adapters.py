"""Greedy parity for dense causal stages, using small local MLX models."""

import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import mlx.core as mx
from mlx.utils import tree_flatten
from mlx_lm.models import llama, qwen3
from mlx_lm.models.cache import KVCache
from mlx_lm.sample_utils import make_sampler

from stage_architectures import stage_adapter_name
from stage_compute import STAGE_ADAPTERS
from stage_checkpoint import load_checkpoint, save_checkpoint
from mlx_worker import WholeModel


class StageAdapterTest(unittest.TestCase):
    def test_split_matches_whole_during_prefill_and_decode(self):
        for module, family in ((qwen3, "qwen3"), (llama, "llama")):
            for tied in (False, True):
                with self.subTest(family=family, tied=tied):
                    config = dict(
                        model_type=family, hidden_size=32, head_dim=8,
                        num_hidden_layers=3, num_attention_heads=4, num_key_value_heads=2,
                        intermediate_size=64, vocab_size=64, max_position_embeddings=128,
                        rms_norm_eps=1e-5, rope_theta=10000, tie_word_embeddings=tied,
                    )
                    mx.random.seed(42)
                    whole = module.Model(module.ModelArgs(**config))
                    weights = tree_flatten(whole.parameters())
                    adapter_class = STAGE_ADAPTERS[stage_adapter_name(config)]
                    stages = []
                    for rank in range(3):
                        model = module.Model(module.ModelArgs(**config))
                        model.load_weights(weights)
                        stages.append(adapter_class(model, rank, rank + 1, rank, 3))
                    caches = [stage.new_caches() for stage in stages]
                    whole_cache = [KVCache() for _ in range(3)]
                    greedy = make_sampler(temp=0)
                    tokens = [1, 4, 8, 16]
                    position = 0
                    for _ in range(6):
                        logits = whole(mx.array([tokens]), cache=whole_cache)
                        expected = int(mx.argmax(logits[:, -1, :], axis=-1).item())
                        hidden = stages[0].embed(tokens)
                        for stage, stage_caches in zip(stages, caches, strict=True):
                            hidden = stage.forward(hidden, stage_caches)
                        self.assertEqual(expected, stages[-1].sample(hidden, greedy))
                        position += len(tokens)
                        self.assertEqual([position] * 3, [stage_caches[0].offset for stage_caches in caches])
                        if position == 4:
                            with tempfile.TemporaryDirectory() as tmp:
                                for rank, stage in enumerate(stages):
                                    path = Path(tmp) / f"{rank}.safetensors"
                                    save_checkpoint(path, caches[rank], family, position, expected, None)
                                    caches[rank], token, seed = load_checkpoint(
                                        path, family, position, stage, False)
                                    self.assertEqual((token, seed), (expected, None))
                        tokens = [expected]

    def test_sliding_llama_checkpoint_is_rejected(self):
        config = dict(model_type="llama", num_hidden_layers=2, max_position_embeddings=128,
                      tie_word_embeddings=True, layer_types=["full_attention", "sliding_attention"])
        with self.assertRaisesRegex(ValueError, "full attention"):
            stage_adapter_name(config)

    def test_whole_model_rejects_checkpoint_selected_code(self):
        with tempfile.TemporaryDirectory() as temp, patch("mlx_worker.load") as load:
            path = Path(temp)
            (path / "config.json").write_text('{"model_file":"custom_architecture.py"}')
            with self.assertRaisesRegex(ValueError, "built-in MLX"):
                WholeModel(path)
            load.assert_not_called()
