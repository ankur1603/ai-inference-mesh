"""Serve whole-model or staged MLX inference behind a private Unix socket."""

import argparse
from contextlib import closing
import json
from pathlib import Path
import select
import socket
import socketserver
import sys

from mlx_lm import load, stream_generate
from mlx_lm.sample_utils import make_sampler


class GenerationHandler(socketserver.StreamRequestHandler):
    def handle(self):
        # The daemon owns the private socket and applies the public request limits.
        line = self.rfile.readline(2 << 20)
        if not line:
            return
        try:
            self.check_client()
            request = json.loads(line)
            prompt = self.server.model.tokenizer.apply_chat_template(
                request["messages"],
                tokenize=True,
                add_generation_prompt=True,
                enable_thinking=False,
            )
            with closing(self.server.model.generate(prompt, request, self.check_client)) as events:
                for event in events:
                    self.send(event)
        except (BrokenPipeError, ConnectionResetError):
            # Closing the generator releases its request-local KV cache.
            return
        except Exception as error:
            print(f"MLX generation failed: {type(error).__name__}", file=sys.stderr)
            try:
                self.send({"error": "MLX generation failed"})
            except (BrokenPipeError, ConnectionResetError):
                pass

    def check_client(self):
        readable, _, _ = select.select([self.connection], [], [], 0)
        if readable and not self.connection.recv(1, socket.MSG_PEEK):
            raise BrokenPipeError

    def send(self, event):
        self.wfile.write((json.dumps(event, ensure_ascii=False) + "\n").encode("utf-8"))


class WholeModel:
    def __init__(self, path):
        config = json.loads((path / "config.json").read_text())
        if not isinstance(config, dict) or "model_file" in config:
            raise ValueError("Whole-model inference requires a built-in MLX architecture")
        self.model, self.tokenizer = load(
            path, tokenizer_config={"trust_remote_code": False},
            model_config={"model_file": None},
        )

    def generate(self, prompt, request, check_client):
        sampler = make_sampler(temp=request["temperature"], top_p=request["top_p"])
        with closing(stream_generate(
            self.model,
            self.tokenizer,
            prompt,
            max_tokens=request["max_tokens"],
            sampler=sampler,
            prompt_progress_callback=lambda *_: check_client(),
        )) as events:
            for event in events:
                yield {
                    "text": event.text,
                    "finish_reason": event.finish_reason or "",
                    "prompt_tokens": event.prompt_tokens,
                    "completion_tokens": event.generation_tokens,
                    "token_id": event.token,
                }


def main():
    if sys.argv[1:] == ["--probe-hybrid-text"]:
        from mlx_lm.models.qwen3_5 import TextModel
        from stage_bundle import HybridTextStage
        from stage_checkpoint import load_checkpoint

        if hasattr(TextModel, "make_cache") and hasattr(HybridTextStage, "validate_restored_cache"):
            print("hybrid_text_v1")
        return
    if sys.argv[1:] == ["--probe-qwen3-moe"]:
        from mlx_lm.models.qwen3_moe import Model, Qwen3MoeSparseMoeBlock
        from mlx_lm.models.switch_layers import SwitchLinear

        if hasattr(Model, "sanitize") and callable(Qwen3MoeSparseMoeBlock) and hasattr(SwitchLinear, "to_quantized"):
            print("qwen3_moe_v1")
        return
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--model", type=Path)
    source.add_argument("--stage-root", type=Path)
    parser.add_argument("--context-limit", type=int)
    parser.add_argument("--hybrid-text", action="store_true")
    parser.add_argument("--socket", type=Path, required=True)
    parser.add_argument("--checkpoint-root", type=Path)
    parser.add_argument("--stage-index", type=int)
    args = parser.parse_args()

    if args.stage_index is not None:
        if not args.stage_root:
            parser.error("--stage-index requires --stage-root")
        from peer_stage import serve

        serve(args.stage_root, args.stage_index, args.socket, args.context_limit, allow_hybrid=args.hybrid_text)
        return
    if args.stage_root:
        from staged_model import StagedModel

        model = StagedModel(args.stage_root.resolve(), args.checkpoint_root)
        if model.rank != 0:
            model.serve_stage()
            return
    else:
        model = WholeModel(args.model)

    with socketserver.UnixStreamServer(str(args.socket), GenerationHandler) as server:
        server.model = model
        server.serve_forever()


if __name__ == "__main__":
    main()
