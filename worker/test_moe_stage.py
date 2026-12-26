"""Compare a quantized Qwen3 MoE checkpoint with its three loaded stages."""

from dataclasses import asdict
from hashlib import sha256
import json
from pathlib import Path
import tempfile
import unittest

import mlx.core as mx
import mlx.nn as nn
from mlx.utils import tree_flatten
from mlx_lm.models.cache import KVCache
from mlx_lm.models.qwen3_moe import Model, ModelArgs
from mlx_lm.utils import load_model

from stage_bundle import load_stage
from stage_checkpoint import load_checkpoint, save_checkpoint


class QwenMoEStageTest(unittest.TestCase):
    def test_quantized_flows_match_the_whole_checkpoint(self):
        args = ModelArgs(
            model_type="qwen3_moe", hidden_size=64, intermediate_size=128,
            num_hidden_layers=3, num_attention_heads=4, num_key_value_heads=2,
            num_experts=8, num_experts_per_tok=2, decoder_sparse_step=1,
            mlp_only_layers=[], moe_intermediate_size=64, rms_norm_eps=1e-6,
            vocab_size=64, head_dim=16, rope_theta=10_000, tie_word_embeddings=False,
            max_position_embeddings=128, norm_topk_prob=True,
        )
        mx.random.seed(42)
        seeded = Model(args)
        overrides = {
            f"model.layers.{rank}.mlp.gate": dict(group_size=32, bits=8)
            for rank in range(3)
        }

        def quantize(path, module):
            if not hasattr(module, "to_quantized"):
                return False
            return overrides.get(path, True)

        nn.quantize(seeded, group_size=32, bits=4, class_predicate=quantize)
        weights = dict(tree_flatten(seeded.parameters()))
        config = asdict(args) | {"quantization": dict(group_size=32, bits=4) | overrides}
        roles = ("ingress", "middle", "egress")
        partitions = [dict(stage=i, start_layer=i, end_layer=i + 1, role=role)
                      for i, role in enumerate(roles)]

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            whole_dir = root / "whole"
            whole_dir.mkdir()
            (whole_dir / "config.json").write_text(json.dumps(config))
            mx.save_safetensors(str(whole_dir / "model.safetensors"), weights)
            whole, _ = load_model(whole_dir)
            (root / "bundle-manifest.json").write_text(json.dumps(
                dict(stage_count=3, layer_count=3, stages=partitions)))
            stages, identities = [], []
            for rank, partition in enumerate(partitions):
                directory = root / f"stage-{rank:03d}"
                directory.mkdir()
                (directory / "config.json").write_text(json.dumps(config))
                selected = {
                    name: value for name, value in weights.items()
                    if name.startswith(f"model.layers.{rank}.")
                    or rank == 0 and name.startswith("model.embed_tokens.")
                    or rank == 2 and name.startswith(("model.norm.", "lm_head."))
                }
                self.assertEqual(selected[f"model.layers.{rank}.mlp.switch_mlp.up_proj.weight"].shape[0], 8)
                shard = directory / "model.safetensors"
                mx.save_safetensors(str(shard), selected)
                record = dict(name=shard.name, bytes=shard.stat().st_size,
                              sha256=sha256(shard.read_bytes()).hexdigest())
                (directory / "partition.json").write_text(json.dumps(dict(
                    **partition, stage_count=3, files=[record], runtime_tensor_names=list(selected))))
                (directory / "runtime.safetensors.index.json").write_text(json.dumps(
                    dict(weight_map=dict.fromkeys(selected, shard.name))))
                stage, _, _, _, _, identity = load_stage(root, rank, 3, isolated=True)
                stages.append(stage)
                identities.append(identity)

            whole_cache = [KVCache() for _ in stages]
            caches = [stage.new_caches() for stage in stages]
            position = 0
            for i, tokens in enumerate(([1, 3, 5], [8, 13], [21], [34])):
                expected = whole(mx.array([tokens]), cache=whole_cache)
                hidden = stages[0].embed(tokens)
                for stage, stage_cache in zip(stages, caches, strict=True):
                    hidden = stage.forward(hidden, stage_cache)
                actual = stages[-1].model.lm_head(stages[-1].backbone.norm(hidden))
                self.assertTrue(mx.allclose(actual, expected, atol=1e-5, rtol=1e-5).item())
                position += len(tokens)

                if i == 1:
                    for rank, (stage, identity) in enumerate(zip(stages, identities, strict=True)):
                        path = root / f"checkpoint-{rank}.safetensors"
                        save_checkpoint(path, caches[rank], identity, position, 1, None)
                        caches[rank], _, _ = load_checkpoint(path, identity, position, stage, False)
