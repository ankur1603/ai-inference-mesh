"""Serve one independently addressable MLX stage over private local IPC."""

from concurrent.futures import ThreadPoolExecutor
import hashlib
from pathlib import Path

import mlx.core as mx
import numpy as np
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_tokenizer

from mlx_decode import forward_batch
from stage_bundle import load_stage, read_json
from stage_checkpoint import load_checkpoint, save_checkpoint
from stage_ipc import serve_stage
from telemetry import StageSample


class Stage:
    def __init__(self, root, rank, *, allow_hybrid=False):
        manifest_path = root / "bundle-manifest.json"
        manifest = read_json(manifest_path)
        size = manifest["stage_count"]
        if size < 2 or not 0 <= rank < size:
            raise ValueError("stage index outside the bundle")
        self.adapter, config, directory, start, end, self.identity = load_stage(
            root, rank, size, isolated=True, allow_hybrid=allow_hybrid
        )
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
            "prefix_cache": True,
            "prefix_sizing": True,
        }
        self.tokenizer = load_tokenizer(directory) if rank == 0 or self.last else None


class Session:
    def __init__(self, stage, request, seed):
        self.stage = stage
        self.caches = stage.adapter.new_caches()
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

    forward_batch = staticmethod(forward_batch)

    def input_hidden(self, message, payload, profile):
        count = message["count"]
        hidden_size = self.stage.info["hidden"]
        if not 0 < count <= 2048 or self.caches[0].offset + count > self.stage.info["context_limit"]:
            raise ValueError("chunk exceeds the stage's token limits")
        if self.stage.rank == 0:
            tokens = message["tokens"]
            if payload or len(tokens) != count:
                raise ValueError("invalid ingress tokens")
            hidden = self.stage.adapter.embed(tokens)
        else:
            if len(payload) != count * hidden_size * 4:
                raise ValueError("activation size does not match the stage")
            with profile.measure("tensor_input_ns"):
                values = np.frombuffer(payload, dtype="<f4").reshape(1, count, hidden_size)
                hidden = mx.array(values).astype(self.stage.adapter.dtype)

        return hidden

    def forward(self, message, payload):
        count = message["count"]
        profile = StageSample()
        hidden = self.input_hidden(message, payload, profile)
        with profile.measure("execution_ns"):
            hidden = self.stage.adapter.forward(hidden, self.caches)
            if not self.stage.last:
                # Materialize before timing the CPU conversion and serialization.
                wire = hidden.astype(mx.float32)
                mx.eval(wire)
            elif not message.get("sample"):
                mx.eval([cache.state for cache in self.caches])
            else:
                token = self.sample(hidden)

        if not self.stage.last:
            # Float32 represents MLX float16 and bfloat16 activations exactly.
            with profile.measure("tensor_output_ns"):
                payload = np.asarray(wire, dtype="<f4").tobytes()
            activation = {
                "kind": "activation", "count": count, "sample": message.get("sample", False),
                "prefill": message.get("prefill", False),
            }
            if message.get("forced_token") is not None:
                activation["forced_token"] = message["forced_token"]
            return profile.reply(activation, self.caches), payload

        if not message.get("sample"):
            return profile.reply({"kind": "result"}, self.caches), b""
        return self.finish_token(message, token, profile)

    def sample(self, hidden):
        if self.seed is not None:
            mx.random.seed(self.seed + self.completion_tokens)
        return self.stage.adapter.sample(hidden, self.sampler)

    def finish_token(self, message, token, profile):
        if message.get("forced_token") is not None:
            token = message["forced_token"]
            if not 0 <= token < self.stage.adapter.vocab_size:
                raise ValueError("replayed token is outside the model vocabulary")
        self.completion_tokens += 1
        stop = token in self.stage.tokenizer.eos_token_ids
        length = self.completion_tokens == self.max_tokens
        if not stop:
            self.detokenizer.add_token(token)
        if stop or length:
            self.detokenizer.finalize()
        result = {
            "kind": "result",
            "token": token,
            "event": {
                "text": self.detokenizer.last_segment,
                "finish_reason": "stop" if stop else "length" if length else "",
                "completion_tokens": self.completion_tokens,
            },
        }
        return profile.reply(result, self.caches), b""

    def resume(self, position, first_token):
        if not self.stage.last or self.completion_tokens != 0 or any(cache.offset != position for cache in self.caches):
            raise ValueError("egress does not have a complete prefill")
        if not 0 <= first_token < self.stage.adapter.vocab_size:
            raise ValueError("first token is outside the model vocabulary")
        self.detokenizer.add_token(first_token)
        _ = self.detokenizer.last_segment
        self.completion_tokens = 1

    def prompt_prefix_size(self, position):
        if self.completion_tokens or not 0 < position < self.stage.info["context_limit"]:
            return 0
        if any(cache.offset != position for cache in self.caches):
            return 0
        return sum(cache.nbytes for cache in self.caches)

    def prompt_prefix(self, message):
        position = message["position"]
        path = Path(message["text"])
        try:
            if self.completion_tokens or not 0 < position < self.stage.info["context_limit"]:
                return False
            if message["kind"] == "prefix_save":
                size = self.prompt_prefix_size(position)
                # Older coordinators reserve for at most 128 MiB of tensor state.
                if not 0 < size <= message.get("artifact_bytes", 128 << 20):
                    return False
                save_checkpoint(path, self.caches, self.stage.identity, position, 0, None)
            else:
                if any(cache.offset for cache in self.caches):
                    return False
                restored, _, _ = load_checkpoint(path, self.stage.identity, position, self.stage.adapter, False)
                mx.eval([cache.state for cache in restored])
                self.caches = restored
            return True
        except (OSError, ValueError, RuntimeError, KeyError):
            # This state is opportunistic. The router can always prefill again.
            return False


def serve(root, rank, socket_path, context_limit=None, *, allow_hybrid=False):
    # Lazy MLX tensors can retain the GPU stream of the thread that created
    # them. Run model loading, session operations and batches on the same
    # thread even as different socket handlers lead each decode batch.
    with ThreadPoolExecutor(max_workers=1, thread_name_prefix="mlx-stage") as executor:
        def compute(operation, *args, **kwargs):
            return executor.submit(operation, *args, **kwargs).result()

        stage = compute(Stage, root.resolve(), rank, allow_hybrid=allow_hybrid)
        if context_limit is not None:
            stage.info["context_limit"] = min(stage.info["context_limit"], context_limit)
        serve_stage(stage, Session, socket_path, compute=compute)
