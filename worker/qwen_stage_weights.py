"""Read full-attention Qwen3 stage weights from approved Safetensors shards."""

import json
from mmap import ACCESS_READ, mmap
import struct

import numpy as np


def read_weights(directory, index):
    weights = {}
    dtypes = {"F32": "<f4", "F16": "<f2", "BF16": "<u2", "U32": "<u4"}
    for name in set(index.values()):
        with (directory / name).open("rb") as stream, mmap(stream.fileno(), 0, access=ACCESS_READ) as data:
            length, = struct.unpack_from("<Q", data)
            if length > min(len(data) - 8, 100_000_000):
                raise ValueError("invalid Safetensors header")
            header = json.loads(data[8:8 + length])
            for key, shard in index.items():
                if shard != name:
                    continue
                entry = header[key]
                start, end = entry["data_offsets"]
                dtype = np.dtype(dtypes[entry["dtype"]])
                if not 0 <= start <= end <= len(data) - 8 - length:
                    raise ValueError("invalid Safetensors offsets")
                raw = data[8 + length + start:8 + length + end]
                tensor = np.frombuffer(raw, dtype=dtype).reshape(entry["shape"])
                if entry["dtype"] == "BF16":
                    tensor = (tensor.astype(np.uint32) << 16).view(np.float32)
                weights[key] = tensor
    return weights


def unpack_affine(packed, scales, biases, spec):
    bits = spec["bits"]
    group = spec["group_size"]
    if bits not in (2, 4, 8) or spec.get("mode", "affine") != "affine":
        raise ValueError("only MLX affine weights packed into 32-bit words are supported")
    if packed.dtype != np.dtype("<u4") or packed.ndim != 2 or scales.shape != biases.shape:
        raise ValueError("invalid MLX affine weight tensors")
    shifts = np.arange(0, 32, bits, dtype=np.uint32)
    unpacked = ((packed[:, :, None] >> shifts) & ((1 << bits) - 1)).reshape(*scales.shape, group)
    return (unpacked * scales[:, :, None] + biases[:, :, None]).reshape(packed.shape[0], -1)


def validate_qwen_stage(config):
    if (config["model_type"] != "qwen3" or config.get("rope_scaling")
            or config.get("use_sliding_window") or config.get("attention_bias")
            or config.get("is_causal", True) is not True
            or config.get("dual_chunk_attention_config")):
        raise ValueError("this runtime requires standard full-attention Qwen3")


def pop_weight(weights, prefix, quantization):
    tensor = weights.pop(prefix + ".weight")
    if tensor.dtype == np.dtype("<u4"):
        tensor = unpack_affine(tensor, weights.pop(prefix + ".scales"),
                               weights.pop(prefix + ".biases"), quantization.get(prefix, quantization))
    return tensor
