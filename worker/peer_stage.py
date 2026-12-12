"""Serve one independently addressable MLX stage over private local IPC."""

import hashlib
import json
from pathlib import Path
from secrets import randbits
import socketserver
import struct
import sys
from tempfile import TemporaryDirectory

import mlx.core as mx
import numpy as np
from mlx_lm.models.cache import KVCache
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_tokenizer

from stage_bundle import load_stage, read_json
from stage_checkpoint import load_checkpoint, save_checkpoint
from stage_compute import run_layers, sample_token

MAX_HEADER = 2 << 20
MAX_PAYLOAD = 64 << 20
CHECKPOINT_CHUNK = 1 << 20


def read_frame(stream):
    prefix = stream.read(4)
    if not prefix:
        return None, b""
    size = struct.unpack("!I", prefix)[0]
    if not 0 < size <= MAX_HEADER:
        raise ValueError("invalid frame header size")
    data = stream.read(size)
    if len(data) != size:
        raise EOFError("incomplete frame header")
    message = json.loads(data)
    count = message.get("payload_bytes", 0)
    if not 0 <= count <= MAX_PAYLOAD:
        raise ValueError("invalid frame payload size")
    payload = stream.read(count)
    if len(payload) != count:
        raise EOFError("incomplete frame payload")
    return message, payload


def write_frame(stream, message, payload=b""):
    header = json.dumps({**message, "payload_bytes": len(payload)}, ensure_ascii=False).encode()
    if len(header) > MAX_HEADER or len(payload) > MAX_PAYLOAD:
        raise ValueError("frame exceeds transport limits")
    stream.write(struct.pack("!I", len(header)))
    stream.write(header)
    if payload:
        stream.write(payload)


class Stage:
    def __init__(self, root, rank, scratch):
        self.scratch = scratch
        manifest_path = root / "bundle-manifest.json"
        manifest = read_json(manifest_path)
        size = manifest["stage_count"]
        if size < 2 or not 0 <= rank < size:
            raise ValueError("stage index outside the bundle")
        self.model, config, directory, start, end, self.identity = load_stage(root, rank, size, isolated=True)
        self.rank = rank
        self.last = rank == size - 1
        self.info = {
            "bundle": hashlib.sha256(manifest_path.read_bytes()).hexdigest(),
            "config": hashlib.sha256((directory / "config.json").read_bytes()).hexdigest(),
            "rank": rank,
            "stages": size,
            "start": start,
            "end": end,
            "layers": manifest["layer_count"],
            "hidden": config["hidden_size"],
            "context_limit": config["max_position_embeddings"],
            "cache_bytes_per_token": 8 * config["num_key_value_heads"] * config["head_dim"] * (end - start),
        }
        self.dtype = self.model.model.layers[0].input_layernorm.weight.dtype
        self.tokenizer = load_tokenizer(directory) if rank == 0 or self.last else None


class Session:
    def __init__(self, stage, request):
        self.stage = stage
        self.caches = [KVCache() for _ in stage.model.model.layers]
        self.max_tokens = request["max_tokens"]
        self.completion_tokens = 0
        self.seed = None
        if stage.last:
            self.sampler = make_sampler(temp=request["temperature"], top_p=request["top_p"])
            self.seed = randbits(31) if request["temperature"] else None
            self.detokenizer = stage.tokenizer.detokenizer
            self.detokenizer.reset()

    def tokenize(self, messages):
        if self.stage.rank != 0:
            raise ValueError("only the ingress stage can tokenize requests")
        return self.stage.tokenizer.apply_chat_template(
            messages, tokenize=True, add_generation_prompt=True, enable_thinking=False,
        )

    def forward(self, message, payload):
        count = message["count"]
        hidden_size = self.stage.info["hidden"]
        if not 0 < count <= 2048 or self.caches[0].offset + count > self.stage.info["context_limit"]:
            raise ValueError("chunk exceeds the stage's token limits")
        if self.stage.rank == 0:
            tokens = message["tokens"]
            if payload or len(tokens) != count:
                raise ValueError("invalid ingress tokens")
            hidden = self.stage.model.model.embed_tokens(mx.array([tokens], dtype=mx.uint32))
        else:
            if len(payload) != count * hidden_size * 4:
                raise ValueError("activation size does not match the stage")
            values = np.frombuffer(payload, dtype="<f4").reshape(1, count, hidden_size)
            hidden = mx.array(values).astype(self.stage.dtype)

        hidden = run_layers(self.stage.model.model, hidden, self.caches)
        if not self.stage.last:
            # Float32 represents MLX float16 and bfloat16 activations exactly.
            payload = np.asarray(hidden.astype(mx.float32), dtype="<f4").tobytes()
            activation = {"kind": "activation", "count": count, "sample": message.get("sample", False)}
            if message.get("forced_token") is not None:
                activation["forced_token"] = message["forced_token"]
            return activation, payload

        if not message.get("sample"):
            mx.eval([cache.state for cache in self.caches])
            return {"kind": "result"}, b""
        if self.seed is not None:
            mx.random.seed(self.seed + self.completion_tokens)
        token = sample_token(self.stage.model, hidden, self.sampler)
        if message.get("forced_token") is not None:
            token = message["forced_token"]
            if not 0 <= token < self.stage.model.args.vocab_size:
                raise ValueError("replayed token is outside the model vocabulary")
        self.completion_tokens += 1
        stop = token in self.stage.tokenizer.eos_token_ids
        length = self.completion_tokens == self.max_tokens
        if not stop:
            self.detokenizer.add_token(token)
        if stop or length:
            self.detokenizer.finalize()
        return {
            "kind": "result",
            "token": token,
            "event": {
                "text": self.detokenizer.last_segment,
                "finish_reason": "stop" if stop else "length" if length else "",
                "completion_tokens": self.completion_tokens,
            },
        }, b""

    def checkpoint(self, message, incoming, outgoing):
        position = message["position"]
        if not 0 < position <= self.stage.info["context_limit"]:
            raise ValueError("invalid checkpoint token position")
        limit = self.stage.info["cache_bytes_per_token"] * position + CHECKPOINT_CHUNK
        with TemporaryDirectory(prefix="stage-cache-", dir=self.stage.scratch) as directory:
            path = Path(directory) / "cache.safetensors"
            if message["kind"] == "snapshot":
                save_checkpoint(
                    path, self.caches, self.stage.identity, position, message["token"], self.seed,
                )
                with path.open("rb") as saved:
                    while chunk := saved.read(CHECKPOINT_CHUNK):
                        write_frame(outgoing, {"kind": "checkpoint_data"}, chunk)
                write_frame(outgoing, {"kind": "checkpoint_done"})
                return

            total = 0
            with path.open("wb") as saved:
                while True:
                    part, data = read_frame(incoming)
                    if part and part["kind"] == "checkpoint_done" and not data:
                        break
                    if not part or part["kind"] != "checkpoint_data" or not 0 < len(data) <= CHECKPOINT_CHUNK:
                        raise ValueError("incomplete checkpoint transfer")
                    total += len(data)
                    if total > limit:
                        raise ValueError("checkpoint exceeds the stage cache size")
                    saved.write(data)
            self.caches, first_token, self.seed = load_checkpoint(
                path, self.stage.identity, position, len(self.caches), self.seed is not None,
            )
            if self.stage.last:
                self.completion_tokens = 1
                self.detokenizer.add_token(first_token)
                _ = self.detokenizer.last_segment
            write_frame(outgoing, {"kind": "restored"})


class StageHandler(socketserver.StreamRequestHandler):
    def handle(self):
        try:
            message, _ = read_frame(self.rfile)
            if not message:
                return
            if message["kind"] == "info":
                write_frame(self.wfile, {"kind": "info", "stage": self.server.stage.info})
                return
            if message["kind"] != "begin":
                raise ValueError("expected a stage session")
            session = Session(self.server.stage, message["generation"])
            write_frame(self.wfile, {"kind": "ready"})
            while True:
                message, payload = read_frame(self.rfile)
                if message is None:
                    return
                if message["kind"] == "tokenize":
                    tokens = session.tokenize(message["messages"])
                    write_frame(self.wfile, {"kind": "tokens", "tokens": tokens})
                elif message["kind"] == "forward":
                    reply, activation = session.forward(message, payload)
                    write_frame(self.wfile, reply, activation)
                elif message["kind"] in ("snapshot", "restore") and not payload:
                    session.checkpoint(message, self.rfile, self.wfile)
                else:
                    raise ValueError("unknown stage operation")
        except (BrokenPipeError, ConnectionResetError, EOFError):
            return
        except Exception as error:
            print(f"MLX stage operation failed: {type(error).__name__}", file=sys.stderr)
            try:
                write_frame(self.wfile, {"kind": "error", "error": "MLX stage operation failed"})
            except (BrokenPipeError, ConnectionResetError):
                pass


def serve(root, rank, socket_path):
    stage = Stage(root.resolve(), rank, socket_path.parent)
    with socketserver.UnixStreamServer(str(socket_path), StageHandler) as server:
        server.stage = stage
        server.serve_forever()
