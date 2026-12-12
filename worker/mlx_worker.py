"""Run one whole-model MLX worker behind a private Unix socket."""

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
            prompt = self.server.tokenizer.apply_chat_template(
                request["messages"],
                tokenize=True,
                add_generation_prompt=True,
                enable_thinking=False,
            )
            sampler = make_sampler(temp=request["temperature"], top_p=request["top_p"])
            with closing(stream_generate(
                self.server.model,
                self.server.tokenizer,
                prompt,
                max_tokens=request["max_tokens"],
                sampler=sampler,
                prompt_progress_callback=lambda *_: self.check_client(),
            )) as events:
                for event in events:
                    self.send({
                        "text": event.text,
                        "finish_reason": event.finish_reason or "",
                        "prompt_tokens": event.prompt_tokens,
                        "completion_tokens": event.generation_tokens,
                    })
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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", type=Path, required=True)
    parser.add_argument("--socket", type=Path, required=True)
    args = parser.parse_args()

    model, tokenizer = load(args.model)
    with socketserver.UnixStreamServer(str(args.socket), GenerationHandler) as server:
        server.model = model
        server.tokenizer = tokenizer
        server.serve_forever()


if __name__ == "__main__":
    main()
