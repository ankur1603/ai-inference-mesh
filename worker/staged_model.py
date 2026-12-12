"""Run a persistent local Qwen3 pipeline on the MLX ring backend."""

from enum import IntEnum
import os
import sys

import mlx.core as mx
from mlx_lm.models.base import create_attention_mask
from mlx_lm.models.cache import KVCache
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_tokenizer

from stage_bundle import load_stage


class Action(IntEnum):
    START = 1
    FORWARD = 2
    RELEASE = 3


class StagedModel:
    def __init__(self, root):
        self.group = mx.distributed.init(backend="ring", strict=True)
        self.rank = self.group.rank()
        self.size = self.group.size()
        self.model, config, stage_dir, start, end = load_stage(root, self.rank, self.size)
        self.backbone = self.model.model
        self.hidden_size = config["hidden_size"]
        # For quantized Qwen3, activations use the dtype of the model's
        # unquantized normalization weights on the preceding stages.
        self.dtype = self.backbone.layers[0].input_layernorm.weight.dtype
        self.tokenizer = load_tokenizer(stage_dir) if self.rank == 0 else None
        self.caches = []
        self.sampler = None
        self._sum([1], mx.int32)
        print(f"stage {self.rank} ready: layers [{start}, {end}), pid={os.getpid()}", file=sys.stderr, flush=True)

    def _sum(self, values, dtype):
        with mx.stream(mx.cpu):
            tensor = mx.array(values, dtype=dtype)
            return mx.distributed.all_sum(tensor, group=self.group, stream=mx.cpu).tolist()

    def _command(self, action=0, length=0, sample=False):
        return self._sum([int(action), length, int(sample)], mx.int32)

    def _start(self, temperature=0.0, top_p=0.0):
        self.caches = [KVCache() for _ in self.backbone.layers]
        temperature, top_p = self._sum([temperature, top_p], mx.float32)
        if self.rank == self.size - 1:
            self.sampler = make_sampler(temp=temperature, top_p=top_p)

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
            token = int(self.sampler(logits - mx.logsumexp(logits, keepdims=True)).item())
        else:
            mx.eval([cache.state for cache in self.caches])
        if sample:
            return self._sum([token], mx.int32)[0]
        return None

    def _dispatch(self, action, length=0, sample=False):
        try:
            self._command(action, length, sample)
        except Exception as error:
            # A broken ring cannot accept another collective in the same process group.
            raise SystemExit(f"staged worker lost the pipeline: {error}") from error

    def _step(self, tokens, sample=False):
        self._dispatch(Action.FORWARD, len(tokens), sample)
        try:
            return self._forward(len(tokens), sample, tokens)
        except Exception as error:
            raise SystemExit(f"staged worker could not execute a layer range: {error}") from error

    def _release(self):
        self.caches = []
        self.sampler = None

    def serve_stage(self):
        while True:
            action, length, sample = self._command()
            if action == Action.START:
                self._start()
            elif action == Action.FORWARD:
                self._forward(length, sample)
            elif action == Action.RELEASE:
                self._release()
            else:
                raise ValueError(f"unknown stage command {action}")

    def generate(self, prompt, request, check_client):
        if not prompt:
            raise ValueError("prompt tokenization produced no tokens")
        max_tokens = request["max_tokens"]
        detokenizer = self.tokenizer.detokenizer
        detokenizer.reset()
        self._dispatch(Action.START)
        try:
            self._start(request["temperature"], request["top_p"])
        except Exception as error:
            raise SystemExit(f"staged worker could not start a session: {error}") from error

        try:
            # Match MLX-LM's prefill layout: retain the last prompt token for sampling.
            for start in range(0, len(prompt) - 1, 2048):
                check_client()
                self._step(prompt[start:min(start + 2048, len(prompt) - 1)])
            check_client()
            token = self._step(prompt[-1:], sample=True)
            for count in range(1, max_tokens + 1):
                stopped = token in self.tokenizer.eos_token_ids
                if not stopped:
                    detokenizer.add_token(token)
                finished = stopped or count == max_tokens
                if finished:
                    detokenizer.finalize()
                yield {
                    "text": detokenizer.last_segment,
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
