"""Run a persistent local Qwen3 pipeline on the MLX ring backend."""

from enum import IntEnum
import os
from secrets import randbits
import sys

import mlx.core as mx
from mlx_lm.models.base import create_attention_mask
from mlx_lm.models.cache import KVCache
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_tokenizer

from stage_bundle import load_stage
from stage_checkpoint import load_checkpoint, save_checkpoint


class Action(IntEnum):
    START = 1
    FORWARD = 2
    RELEASE = 3
    SAVE = 4
    RESTORE = 5


class StagedModel:
    def __init__(self, root, checkpoint_root):
        self.group = mx.distributed.init(backend="ring", strict=True)
        self.rank = self.group.rank()
        self.size = self.group.size()
        self.model, config, stage_dir, start, end, self.identity = load_stage(root, self.rank, self.size)
        self.checkpoint_root = checkpoint_root
        self.checkpoint_id = 0
        self.backbone = self.model.model
        self.hidden_size = config["hidden_size"]
        # For quantized Qwen3, activations use the dtype of the model's
        # unquantized normalization weights on the preceding stages.
        self.dtype = self.backbone.layers[0].input_layernorm.weight.dtype
        self.tokenizer = load_tokenizer(stage_dir) if self.rank == 0 else None
        self.caches = []
        self.sampler = None
        self.sampler_seed = None
        self.sample_index = 0
        self._sum([1], mx.int32)
        print(f"stage {self.rank} ready: layers [{start}, {end}), pid={os.getpid()}", file=sys.stderr, flush=True)

    def _sum(self, values, dtype):
        with mx.stream(mx.cpu):
            tensor = mx.array(values, dtype=dtype)
            return mx.distributed.all_sum(tensor, group=self.group, stream=mx.cpu).tolist()

    def _command(self, action=0, length=0, extra=0):
        return self._sum([int(action), length, int(extra)], mx.int32)

    def _start(self, checkpoint_id, temperature=0.0, top_p=0.0):
        self.checkpoint_id = checkpoint_id
        self.caches = [KVCache() for _ in self.backbone.layers]
        temperature, top_p = self._sum([temperature, top_p], mx.float32)
        if self.rank == self.size - 1:
            self.sampler = make_sampler(temp=temperature, top_p=top_p)
            self.sampler_seed = randbits(31) if temperature else None
            self.sample_index = 0

    def _forward(self, length, sample, tokens=None):
        if self.rank == 0:
            hidden = self.backbone.embed_tokens(mx.array([tokens], dtype=mx.uint32))
        else:
            template = mx.zeros((1, length, self.hidden_size), dtype=self.dtype)
            hidden = mx.distributed.recv_like(template, self.rank - 1, group=self.group)
            mx.eval(hidden)

        mask = create_attention_mask(hidden, self.caches[0])
        for layer, cache in zip(self.backbone.layers, self.caches, strict=True):
            hidden = layer(hidden, mask, cache)
        last = self.rank == self.size - 1
        token = 0
        if not last:
            mx.eval(mx.distributed.send(hidden, self.rank + 1, group=self.group))
        elif sample:
            hidden = self.backbone.norm(hidden[:, -1:, :])
            if self.model.args.tie_word_embeddings:
                logits = self.backbone.embed_tokens.as_linear(hidden)
            else:
                logits = self.model.lm_head(hidden)
            logits = logits[:, -1, :]
            if self.sampler_seed is not None:
                # The egress worker owns sampling. Derive each step's random
                # stream from the session seed so a new process can resume it.
                mx.random.seed(self.sampler_seed + self.sample_index)
            token = int(self.sampler(logits - mx.logsumexp(logits, keepdims=True)).item())
            self.sample_index += 1
        else:
            mx.eval([cache.state for cache in self.caches])
        if sample:
            return self._sum([token], mx.int32)[0]
        return None

    def _dispatch(self, action, length=0, extra=0):
        try:
            self._command(action, length, extra)
        except Exception as error:
            # A broken ring cannot accept another collective in the same process group.
            raise SystemExit(f"staged worker lost the pipeline: {error}") from error

    def _step(self, tokens, sample=False):
        self._dispatch(Action.FORWARD, len(tokens), sample)
        try:
            return self._forward(len(tokens), sample, tokens)
        except Exception as error:
            raise SystemExit(f"staged worker could not execute a layer range: {error}") from error

    def _checkpoint(self, position, *, restore=False, first_token=0):
        ready = 0
        restored_token = 0
        try:
            path = self.checkpoint_root / str(self.checkpoint_id) / f"stage-{self.rank:03d}.safetensors"
            egress = self.rank == self.size - 1
            if restore:
                self.caches, token, seed = load_checkpoint(
                    path, self.identity, position, len(self.backbone.layers), egress and self.sampler_seed is not None,
                )
                if egress:
                    self.sampler_seed = seed
                    self.sample_index = 1
                    restored_token = token
            else:
                save_checkpoint(path, self.caches, self.identity, position, first_token, self.sampler_seed)
            ready = 1
        except Exception as error:
            print(f"stage {self.rank} KV checkpoint failed: {error}", file=sys.stderr, flush=True)
        try:
            count, token = self._sum([ready, restored_token], mx.int32)
        except Exception as error:
            raise SystemExit(f"staged worker lost the checkpoint collective: {error}") from error
        return count == self.size, token

    def _release(self):
        self.caches = []
        self.sampler = None
        self.sampler_seed = None
        self.checkpoint_id = 0

    def serve_stage(self):
        while True:
            action, length, extra = self._command()
            if action == Action.START:
                self._start(length)
            elif action == Action.FORWARD:
                self._forward(length, extra)
            elif action == Action.RELEASE:
                self._release()
            elif action == Action.SAVE:
                self._checkpoint(length, first_token=extra)
            elif action == Action.RESTORE:
                self._checkpoint(length, restore=True)
            else:
                raise ValueError(f"unknown stage command {action}")

    def generate(self, prompt, request, check_client):
        if not prompt:
            raise ValueError("prompt tokenization produced no tokens")
        max_tokens = request["max_tokens"]
        checkpoint_id = request.get("checkpoint_id", 0)
        replay = request.get("replay_tokens") or []
        detokenizer = self.tokenizer.detokenizer
        detokenizer.reset()
        self._dispatch(Action.START, checkpoint_id)
        try:
            self._start(checkpoint_id, request["temperature"], request["top_p"])
        except Exception as error:
            raise SystemExit(f"staged worker could not start a session: {error}") from error

        try:
            if request.get("restore"):
                self._dispatch(Action.RESTORE, len(prompt))
                ready, token = self._checkpoint(len(prompt), restore=True)
                if not ready:
                    raise ValueError("could not restore a complete KV checkpoint")
            else:
                # Match MLX-LM's prefill layout: retain the last prompt token for sampling.
                for start in range(0, len(prompt) - 1, 2048):
                    check_client()
                    self._step(prompt[start:min(start + 2048, len(prompt) - 1)])
                check_client()
                token = self._step(prompt[-1:], sample=True)
                if checkpoint_id and token not in self.tokenizer.eos_token_ids:
                    check_client()
                    self._dispatch(Action.SAVE, len(prompt), token)
                    ready, _ = self._checkpoint(len(prompt), first_token=token)
                    if ready:
                        yield {"checkpoint_ready": True}
            for count in range(1, max_tokens + 1):
                replaying = count <= len(replay)
                if replaying:
                    # Replay the tokens the client actually received, while advancing
                    # the sampler and detokenizer exactly once per position.
                    token = replay[count - 1]
                stopped = token in self.tokenizer.eos_token_ids
                if not stopped:
                    detokenizer.add_token(token)
                finished = stopped or count == max_tokens
                if finished:
                    detokenizer.finalize()
                text = detokenizer.last_segment
                if not replaying:
                    yield {
                        "text": text,
                        "finish_reason": "stop" if stopped else "length" if finished else "",
                        "prompt_tokens": len(prompt),
                        "completion_tokens": count,
                        "token_id": token,
                    }
                if finished:
                    break
                check_client()
                token = self._step([token], sample=True)
        except SystemExit:
            self._release()
            raise
        finally:
            # Client cancellation must also release the follower ranks.
            if self.caches:
                try:
                    self._dispatch(Action.RELEASE)
                finally:
                    self._release()
