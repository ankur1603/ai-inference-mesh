"""Serve one independently addressable MLX stage over private local IPC."""

import hashlib
import json
import socketserver
import struct
import sys

import mlx.core as mx
import numpy as np
from mlx_lm.models.cache import KVCache
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_tokenizer

from stage_bundle import load_stage, read_json
from stage_compute import run_layers, sample_token

MAX_HEADER = 2 << 20
MAX_PAYLOAD = 64 << 20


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
    def __init__(self, root, rank):
        manifest_path = root / "bundle-manifest.json"
        manifest = read_json(manifest_path)
        size = manifest["stage_count"]
        if size < 2 or not 0 <= rank < size:
            raise ValueError("stage index outside the bundle")
        self.model, config, directory, start, end, _ = load_stage(root, rank, size, isolated=True)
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
        }
        self.dtype = self.model.model.layers[0].input_layernorm.weight.dtype
        self.tokenizer = load_tokenizer(directory) if rank == 0 or self.last else None


class Session:
    def __init__(self, stage, request, seed):
        self.stage = stage
        self.caches = [KVCache() for _ in stage.model.model.layers]
        self.max_tokens = request["max_tokens"]
        self.completion_tokens = 0
        self.seed = None
        if stage.last:
            self.sampler = make_sampler(temp=request["temperature"], top_p=request["top_p"])
            self.seed = seed if request["temperature"] else None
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
            activation = {
                "kind": "activation", "count": count, "sample": message.get("sample", False),
                "prefill": message.get("prefill", False),
            }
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

    def resume(self, position, first_token):
        if not self.stage.last or self.completion_tokens != 0 or any(cache.offset != position for cache in self.caches):
            raise ValueError("egress does not have a complete prefill")
        if not 0 <= first_token < self.stage.model.args.vocab_size:
            raise ValueError("first token is outside the model vocabulary")
        self.detokenizer.add_token(first_token)
        _ = self.detokenizer.last_segment
        self.completion_tokens = 1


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
            session = Session(self.server.stage, message["generation"], message.get("seed", 0))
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
                elif message["kind"] == "resume" and not payload:
                    session.resume(message["position"], message.get("token", 0))
                    write_frame(self.wfile, {"kind": "restored"})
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
    stage = Stage(root.resolve(), rank)
    with socketserver.UnixStreamServer(str(socket_path), StageHandler) as server:
        server.stage = stage
        server.serve_forever()
