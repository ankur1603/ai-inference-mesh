"""Stream one verified Qwen3 stage into Q8_0 GGUF using bounded row buffers."""

from dataclasses import dataclass
import json
import math
from pathlib import Path
import struct
from typing import Callable

import gguf
import numpy as np

from llama_stage_weights import TENSORS, add_stage_metadata
from qwen_stage_weights import unpack_affine, validate_qwen_stage


DTYPES = {"F16": "<f2", "F32": "<f4", "BF16": "<u2", "U32": "<u4"}
Q8 = gguf.GGMLQuantizationType.Q8_0
CHUNK_ELEMENTS = 1 << 18


@dataclass(frozen=True)
class Tensor:
    path: Path
    offset: int
    shape: tuple
    dtype: str

    def rows(self, start, count):
        dtype = np.dtype(DTYPES[self.dtype])
        width = self.shape[-1] if len(self.shape) == 2 else 1
        with self.path.open("rb") as file:
            file.seek(self.offset + start * width * dtype.itemsize)
            data = np.fromfile(file, dtype=dtype, count=count * width)
        if self.dtype == "BF16":
            data = (data.astype(np.uint32) << 16).view(np.float32)
        return data.reshape((count, width) if len(self.shape) == 2 else (count,))


def tensor_metadata(directory, index):
    tensors = {}
    for name in sorted(set(index.values())):
        path = directory / name
        with path.open("rb") as file:
            length, = struct.unpack("<Q", file.read(8))
            size = path.stat().st_size - length - 8
            if not 0 < length <= 16 << 20 or size < 0:
                raise ValueError("invalid stage Safetensors header")
            header = json.loads(file.read(length))
        for key, shard in index.items():
            if shard != name:
                continue
            entry = header[key]
            start, end = entry["data_offsets"]
            dtype = entry["dtype"]
            shape = tuple(entry["shape"])
            if not (1 <= len(shape) <= 2 and all(type(n) is int and 0 < n <= 1 << 20 for n in shape)
                    and 0 <= start < end <= size and dtype in DTYPES
                    and end - start == math.prod(shape) * np.dtype(DTYPES[dtype]).itemsize):
                raise ValueError(f"invalid stage tensor: {key}")
            tensors[key] = Tensor(path, 8 + length + start, shape, dtype)
    return tensors


@dataclass(frozen=True)
class Projection:
    shape: tuple
    read: Callable[[int, int], np.ndarray]

    @property
    def qtype(self):
        if len(self.shape) == 2 and self.shape[1] % 32 == 0:
            return Q8
        return gguf.GGMLQuantizationType.F16 if len(self.shape) == 2 else gguf.GGMLQuantizationType.F32

    def layout(self):
        if self.qtype == Q8:
            return gguf.quant_shape_to_byte_shape(self.shape, Q8), np.dtype("uint8")
        return self.shape, np.dtype("<f2" if len(self.shape) == 2 else "<f4")

    def write(self, output):
        width = self.shape[1] if len(self.shape) == 2 else 1
        rows = max(1, CHUNK_ELEMENTS // width)
        for start in range(0, self.shape[0], rows):
            values = self.read(start, min(rows, self.shape[0] - start))
            if not np.isfinite(values).all():
                raise ValueError("non-finite weights in native stage")
            if self.qtype == Q8:
                packed = gguf.quantize(values.astype(np.float32, copy=False), Q8)
            else:
                packed = values.astype(self.layout()[1], copy=False)
            packed.tofile(output)


def projection(tensors, key, quantization):
    tensor = tensors.pop(key + ".weight")
    if tensor.dtype != "U32":
        return Projection(tensor.shape, tensor.rows)
    scales = tensors.pop(key + ".scales")
    biases = tensors.pop(key + ".biases")
    spec = quantization.get(key, quantization)
    bits, group = spec["bits"], spec["group_size"]
    if bits not in (2, 4, 8) or type(group) is not int or not 0 < group <= 1 << 16:
        raise ValueError("unsupported native affine weights")
    shape = (tensor.shape[0], tensor.shape[1] * (32 // bits))
    if (shape[1] % 32 != 0 or len(scales.shape) != 2 or scales.shape != biases.shape or
            scales.shape[0] != shape[0] or scales.shape[1] * group != shape[1]):
        raise ValueError("invalid native affine weight shape")

    def read(start, count):
        return unpack_affine(tensor.rows(start, count), scales.rows(start, count),
                             biases.rows(start, count), spec)
    return Projection(shape, read)


def write_q8_stage(path, directory, index, config, start, end, role, limit, *, estimate=False):
    validate_qwen_stage(config)
    if limit < 16 << 20:
        raise ValueError("insufficient GGUF header reservation")
    hidden = config["hidden_size"]
    vocab = config["vocab_size"] if role != "middle" else 3
    if not 0 < hidden <= 65536 or not 3 <= vocab <= 262144:
        raise ValueError("unsupported native stage dimensions")
    weights = tensor_metadata(directory, index)
    quant = config.get("quantization", {})
    if role == "middle":
        embedding = Projection((3, hidden), lambda _, count: np.zeros((count, hidden), dtype=np.float32))
    else:
        key = "lm_head" if role == "egress" and not config["tie_word_embeddings"] else "model.embed_tokens"
        embedding = projection(weights, key, quant)
        if embedding.shape != (vocab, hidden):
            raise ValueError("invalid native endpoint projection")
    norm = (projection(weights, "model.norm", quant) if role == "egress" else
            Projection((hidden,), lambda _, count: np.ones(count, dtype=np.float32)))
    tensors = {"token_embd.weight": embedding, "output_norm.weight": norm}
    for layer in range(start, end):
        for source, destination in TENSORS.items():
            value = projection(weights, f"model.layers.{layer}.{source}", quant)
            if len(value.shape) == 2 and value.shape[1] > 65536:
                raise ValueError("native stage matrix is too wide")
            tensors[f"blk.{layer - start}.{destination}.weight"] = value
    if weights:
        raise ValueError("unrecognized tensors in native stage")
    writer = gguf.GGUFWriter(path, "qwen3")
    sizes = {}
    try:
        add_stage_metadata(writer, config, start, end, role)
        for name, value in tensors.items():
            shape, dtype = value.layout()
            size = math.prod(shape) * dtype.itemsize
            sizes[name] = size
            writer.add_tensor_info(name, shape, dtype, size, raw_dtype=value.qtype)
        if estimate:
            return (16 << 20) + sum(writer.ggml_pad(size, writer.data_alignment) for size in sizes.values())
        writer.write_header_to_file()
        writer.write_kv_data_to_file()
        writer.write_ti_data_to_file()
    finally:
        writer.close()

    # Append encoded rows after the GGUF header, with per-tensor alignment.
    with path.open("ab") as output:
        required = writer.ggml_pad(output.tell(), writer.data_alignment)
        required += sum(writer.ggml_pad(size, writer.data_alignment) for size in sizes.values())
        if required > limit:
            raise ValueError(f"quantized stage needs {required} bytes, disk reservation is {limit}")
        writer.write_padding(output, output.tell())
        for name, value in tensors.items():
            offset = output.tell()
            value.write(output)
            if output.tell() - offset != sizes[name]:
                raise ValueError(f"incomplete GGUF tensor: {name}")
            writer.write_padding(output, sizes[name])
        output.flush()
        if output.tell() != required:
            raise ValueError("incomplete GGUF stage")
