"""Run a verified Qwen3 middle stage with vLLM's CUDA layers and attention."""

import argparse
from hashlib import sha256
from math import ceil
from pathlib import Path
import time

import numpy as np
import torch
from transformers import Qwen3Config
from vllm.config import AttentionConfig, CacheConfig, VllmConfig, set_current_vllm_config
from vllm.distributed import destroy_distributed_environment, destroy_model_parallel
from vllm.distributed import init_distributed_environment, initialize_model_parallel
from vllm.forward_context import set_forward_context
from vllm.model_executor.models.qwen3 import Qwen3DecoderLayer
from vllm.transformers_utils.config import patch_rope_parameters
from vllm.utils.torch_utils import set_default_torch_dtype
from vllm.v1.attention.backends.flash_attn import FlashAttentionBackend, FlashAttentionMetadata
from vllm.v1.attention.backends.utils import set_kv_cache_layout

from qwen_stage_weights import pop_weight, read_weights, validate_qwen_stage
from stage_ipc import serve_stage
from stage_layout import read_json, verify_stage


BLOCK_SIZE = 16
FUSED_WEIGHTS = {
    "self_attn.qkv_proj": ("self_attn.q_proj", "self_attn.k_proj", "self_attn.v_proj"),
    "mlp.gate_up_proj": ("mlp.gate_proj", "mlp.up_proj"),
}


@torch.inference_mode()
def load_layer(layer, prefix, weights, quantization):
    for name, parameter in layer.named_parameters():
        module, suffix = name.rsplit(".", 1)
        if suffix != "weight":
            raise ValueError(f"unsupported Qwen3 parameter {prefix}.{name}")
        sources = FUSED_WEIGHTS.get(module, (module,))
        tensors = [pop_weight(weights, f"{prefix}.{source}", quantization) for source in sources]
        values = tensors[0] if len(tensors) == 1 else np.concatenate(tensors, axis=0)
        if values.shape != tuple(parameter.shape):
            raise ValueError(f"invalid Qwen3 weight shape for {prefix}.{name}")
        parameter.copy_(torch.from_numpy(np.array(values, copy=True)))


class Stage:
    def __init__(self, root, rank, context_limit, rendezvous):
        bundle_path = root / "bundle-manifest.json"
        bundle = read_json(bundle_path)
        size = bundle["stage_count"]
        if not 0 < rank < size - 1:
            raise ValueError("vLLM workers in this experiment serve Qwen3 middle stages")
        manifest, config, directory, index = verify_stage(root, rank, size, isolated=True)
        validate_qwen_stage(config)
        start, end = manifest["start_layer"], manifest["end_layer"]
        self.info = {
            "bundle": sha256(bundle_path.read_bytes()).hexdigest(),
            "config": sha256((directory / "config.json").read_bytes()).hexdigest(),
            "rank": rank, "stages": size, "start": start, "end": end,
            "layers": bundle["layer_count"], "hidden": config["hidden_size"],
            "context_limit": min(context_limit, config["max_position_embeddings"]),
        }
        self.device = torch.device("cuda", 0)
        self.dtype = torch.float16
        self.config = VllmConfig(
            optimization_level=0,
            cache_config=CacheConfig(block_size=BLOCK_SIZE, cache_dtype="float16", enable_prefix_caching=False),
            attention_config=AttentionConfig(backend="FLASH_ATTN"),
        )
        hf_config = Qwen3Config(**config)
        patch_rope_parameters(hf_config)
        weights = read_weights(directory, index)
        quantization = config.get("quantization", {})
        blocks = ceil(self.info["context_limit"] / BLOCK_SIZE)
        self.block_table = torch.arange(blocks, device=self.device, dtype=torch.int32).unsqueeze(0)
        self.positions = torch.arange(self.info["context_limit"], device=self.device, dtype=torch.int64)
        self.layers = []
        with set_current_vllm_config(self.config):
            set_kv_cache_layout("NHD")
            init_distributed_environment(world_size=1, rank=0, local_rank=0, backend="gloo",
                                         distributed_init_method=rendezvous.as_uri())
            initialize_model_parallel(backend="gloo")
        with set_current_vllm_config(self.config), set_default_torch_dtype(self.dtype), torch.device(self.device):
            for index in range(start, end):
                prefix = f"model.layers.{index}"
                layer = Qwen3DecoderLayer(hf_config, cache_config=self.config.cache_config, prefix=prefix).eval()
                load_layer(layer, prefix, weights, quantization)
                attention = layer.self_attn.attn
                attention.process_weights_after_loading(self.dtype)
                shape = FlashAttentionBackend.get_kv_cache_shape(
                    blocks, BLOCK_SIZE, attention.num_kv_heads, attention.head_size,
                )
                attention.kv_cache = torch.zeros(shape, device=self.device, dtype=self.dtype)
                self.layers.append(layer)
        if weights:
            raise ValueError("unrecognized tensors in Qwen3 middle stage")
        self.attention_names = [layer.self_attn.attn.layer_name for layer in self.layers]

    @torch.inference_mode()
    def forward(self, values, start, end):
        count = end - start
        positions = self.positions[start:end]
        metadata = FlashAttentionMetadata(
            num_actual_tokens=count, max_query_len=count,
            query_start_loc=torch.tensor([0, count], device=self.device, dtype=torch.int32),
            max_seq_len=end, seq_lens=torch.tensor([end], device=self.device, dtype=torch.int32),
            block_table=self.block_table, slot_mapping=positions,
            use_cascade=False, common_prefix_len=0, cu_prefix_query_lens=None,
            prefix_kv_lens=None, suffix_kv_lens=None,
        )
        slot_mapping = dict.fromkeys(self.attention_names, positions)
        hidden = torch.from_numpy(values).to(device=self.device, dtype=self.dtype)
        residual = None
        with set_current_vllm_config(self.config), set_forward_context(
            metadata, self.config, num_tokens=count, slot_mapping=slot_mapping,
        ):
            for layer in self.layers:
                hidden, residual = layer(positions, hidden, residual)
        # Mesh hands off one residual tensor at stage boundaries.
        return (hidden + residual).float().cpu().numpy()


class Session:
    def __init__(self, stage, _generation, _seed):
        self.stage = stage
        self.position = 0

    def forward(self, message, payload):
        count = message["count"]
        end = self.position + count
        width = self.stage.info["hidden"]
        if not 0 < count <= 2048 or end > self.stage.info["context_limit"]:
            raise ValueError("chunk exceeds the stage's token limits")
        if len(payload) != count * width * 4:
            raise ValueError("activation size does not match the stage")
        values = np.frombuffer(payload, dtype="<f4").reshape(count, width).copy()
        started = time.perf_counter_ns()
        output = self.stage.forward(values, self.position, end)
        self.position = end
        reply = {"kind": "activation", "count": count, "prefill": message.get("prefill", False),
                 "sample": message.get("sample", False),
                 "worker_profile": {"execution_ns": time.perf_counter_ns() - started}}
        if message.get("forced_token") is not None:
            reply["forced_token"] = message["forced_token"]
        return reply, output.astype("<f4", copy=False).tobytes()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage-root", required=True, type=Path)
    parser.add_argument("--stage-index", required=True, type=int)
    parser.add_argument("--context-limit", type=int, default=4096)
    parser.add_argument("--socket", required=True, type=Path)
    args = parser.parse_args()
    if not 1 <= args.context_limit <= 4096:
        parser.error("--context-limit must be in 1..4096")
    if not torch.cuda.is_available() or torch.version.cuda is None or torch.cuda.get_device_capability(0) < (8, 0):
        parser.error("this experiment requires an NVIDIA CUDA GPU with compute capability 8.0 or newer")
    torch.cuda.set_device(0)
    try:
        stage = Stage(args.stage_root.resolve(), args.stage_index, args.context_limit,
                      args.socket.absolute().with_name("vllm-rendezvous"))
        # Check real attention and cache writes before announcing readiness.
        probe = Session(stage, {}, 0)
        remaining = min(BLOCK_SIZE + 2, stage.info["context_limit"])
        for count in (remaining - 1, 1) if remaining > 1 else (1,):
            payload = np.linspace(-0.2, 0.2, count * stage.info["hidden"], dtype="<f4").tobytes()
            _, output = probe.forward({"count": count}, payload)
            if not np.isfinite(np.frombuffer(output, dtype="<f4")).all():
                raise RuntimeError("vLLM stage produced non-finite activations")
        serve_stage(stage, Session, args.socket, max_sessions=1)
    finally:
        destroy_model_parallel()
        destroy_distributed_environment()


if __name__ == "__main__":
    main()
