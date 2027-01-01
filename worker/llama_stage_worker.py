"""Serve a Qwen3 stage using a native llama.cpp model and Mesh's stage IPC."""

import argparse
import ctypes as ct
from hashlib import sha256
import os
from pathlib import Path
import sys
import tempfile
import time

import numpy as np

from llama_stage_weights import write_stage_gguf
from stage_ipc import serve_stage
from stage_layout import read_json, verify_stage


ENDPOINT_ROLES = {"ingress": 0, "egress": 2}


def endpoint_tokenizer(directory):
    from transformers import AutoTokenizer
    tokenizer = AutoTokenizer.from_pretrained(directory, local_files_only=True, trust_remote_code=False)
    if not tokenizer.is_fast or not tokenizer.chat_template:
        raise ValueError("native endpoints require a fast tokenizer and a chat template")
    return tokenizer


class NativeModel:
    def __init__(self, library, model, role):
        self.lib = ct.CDLL(str(library))
        self.lib.mesh_stage_load.argtypes = [ct.c_char_p]
        self.lib.mesh_stage_load.restype = ct.c_void_p
        self.lib.mesh_stage_unload.argtypes = [ct.c_void_p]
        self.lib.mesh_stage_unload.restype = None
        self.lib.mesh_stage_open.argtypes = [ct.c_void_p, ct.c_uint32, ct.c_int]
        self.lib.mesh_stage_open.restype = ct.c_void_p
        self.lib.mesh_stage_close.argtypes = [ct.c_void_p]
        self.lib.mesh_stage_close.restype = None
        array = np.ctypeslib.ndpointer(dtype=np.float32, flags=("C_CONTIGUOUS", "ALIGNED"))
        self.lib.mesh_stage_forward.argtypes = [ct.c_void_p, array, ct.c_int, array]
        self.lib.mesh_stage_forward.restype = ct.c_int
        if role in ENDPOINT_ROLES:
            self.lib.mesh_stage_role.argtypes = [ct.c_void_p]
            self.lib.mesh_stage_role.restype = ct.c_int
            tokens = np.ctypeslib.ndpointer(dtype=np.int32, flags=("C_CONTIGUOUS", "ALIGNED"))
            if role == "ingress":
                self.lib.mesh_stage_ingress.argtypes = [ct.c_void_p, tokens, ct.c_int, array]
                self.lib.mesh_stage_ingress.restype = ct.c_int
            else:
                self.lib.mesh_stage_egress.argtypes = [
                    ct.c_void_p, array, ct.c_int, ct.c_int, ct.c_float, ct.c_float, ct.c_uint32, ct.POINTER(ct.c_int32),
                ]
                self.lib.mesh_stage_egress.restype = ct.c_int
        self.handle = self.lib.mesh_stage_load(os.fsencode(model))
        if not self.handle:
            raise RuntimeError("llama.cpp could not load the stage weights")
        if role in ENDPOINT_ROLES and self.lib.mesh_stage_role(self.handle) != ENDPOINT_ROLES[role]:
            self.close()
            raise RuntimeError("llama.cpp loaded an incompatible stage role")

    def close(self):
        self.lib.mesh_stage_unload(self.handle)


class Stage:
    def __init__(self, root, rank, library, threads, working_dir, *, gguf_path=None):
        manifest_path = root / "bundle-manifest.json"
        bundle = read_json(manifest_path)
        size = bundle["stage_count"]
        if size < 2 or not 0 <= rank < size:
            raise ValueError("stage index outside the bundle")
        manifest, config, directory, index = verify_stage(root, rank, size, isolated=True)
        start, end = manifest["start_layer"], manifest["end_layer"]
        self.info = {
            "bundle": sha256(manifest_path.read_bytes()).hexdigest(),
            "config": sha256((directory / "config.json").read_bytes()).hexdigest(),
            "rank": rank, "stages": size, "start": start, "end": end,
            "layers": bundle["layer_count"], "hidden": config["hidden_size"],
            "context_limit": config["max_position_embeddings"],
        }
        self.threads = threads
        converted = working_dir / "stage.gguf"
        self.rank = rank
        self.last = rank == size - 1
        role = "egress" if self.last else "ingress" if rank == 0 else "middle"
        if manifest["role"] != role:
            raise ValueError("native stage role does not match its rank")
        self.tokenizer = endpoint_tokenizer(directory) if role in ENDPOINT_ROLES else None
        self.vocab = config["vocab_size"]
        self.stop_tokens = set()
        if self.last:
            generation = directory / "generation_config.json"
            eos = (read_json(generation).get("eos_token_id") if generation.is_file() else None)
            if eos is None:
                eos = config.get("eos_token_id", self.tokenizer.eos_token_id)
            self.stop_tokens.update(eos if isinstance(eos, list) else [eos])
            self.stop_tokens.discard(None)
        if gguf_path is None:
            write_stage_gguf(converted, directory, index, config, start, end, role=role)
        self.model = NativeModel(library, gguf_path or converted, role)

    def close(self):
        self.model.close()


class Session:
    def __init__(self, stage, request, seed):
        self.stage = stage
        self.request = request
        self.seed = seed
        self.completion_tokens = 0
        if stage.last:
            from tokenizers.decoders import DecodeStream
            self.decoder = DecodeStream(skip_special_tokens=True)
        self.info = stage.info
        self.position = 0
        self.lib = stage.model.lib
        self.handle = self.lib.mesh_stage_open(stage.model.handle, self.info["context_limit"], stage.threads)
        if not self.handle:
            raise RuntimeError("llama.cpp could not allocate the stage KV context")

    def close(self):
        self.lib.mesh_stage_close(self.handle)

    def tokenize(self, messages):
        if self.stage.rank != 0:
            raise ValueError("only the ingress stage can tokenize requests")
        return self.stage.tokenizer.apply_chat_template(
            messages, tokenize=True, add_generation_prompt=True, enable_thinking=False, return_dict=False,
        )

    def resume(self, position, first_token):
        if not self.stage.last or self.position != position or self.completion_tokens != 0:
            raise ValueError("egress does not have a complete prefill")
        self.decode_token(first_token)

    def decode_token(self, token):
        if not 0 <= token < self.stage.vocab:
            raise ValueError("sampled token is outside the model vocabulary")
        self.completion_tokens += 1
        if token in self.stage.stop_tokens:
            return ""
        return self.decoder.step(self.stage.tokenizer.backend_tokenizer, token) or ""

    def forward(self, message, payload):
        count = message["count"]
        width = self.info["hidden"]
        if not 0 < count <= 2048 or self.position + count > self.info["context_limit"]:
            raise ValueError("chunk exceeds the stage's token limits")
        if self.stage.rank == 0:
            tokens = message["tokens"]
            if payload or len(tokens) != count or any(not 0 <= token < self.stage.vocab for token in tokens):
                raise ValueError("invalid ingress tokens")
            values = np.asarray(tokens, dtype=np.int32)
        else:
            if len(payload) != count * width * 4:
                raise ValueError("activation size does not match the stage")
            values = np.asarray(np.frombuffer(payload, dtype="<f4"), dtype=np.float32)
        started = time.perf_counter_ns()
        if self.stage.last:
            forced = message.get("forced_token")
            sample = bool(message.get("sample"))
            token = ct.c_int32()
            rc = self.lib.mesh_stage_egress(
                self.handle, values, count, sample and forced is None,
                self.request.get("temperature", 0), self.request.get("top_p", 1),
                (self.seed + self.completion_tokens) % 0xFFFFFFFF, ct.byref(token),
            )
        else:
            result = np.empty((count, width), dtype=np.float32)
            forward = self.lib.mesh_stage_ingress if self.stage.rank == 0 else self.lib.mesh_stage_forward
            rc = forward(self.handle, values, count, result)
        execution = time.perf_counter_ns() - started
        if rc != 0:
            raise RuntimeError(f"llama.cpp stage evaluation failed ({rc})")
        self.position += count
        if self.stage.last:
            reply = {"kind": "result", "worker_profile": {"execution_ns": execution}}
            if sample:
                selected = token.value if forced is None else forced
                text = self.decode_token(selected)
                finish = "stop" if selected in self.stage.stop_tokens else ""
                if not finish and self.completion_tokens >= self.request["max_tokens"]:
                    finish = "length"
                reply.update(token=selected, event={"text": text, "finish_reason": finish,
                                                   "completion_tokens": self.completion_tokens})
            return reply, b""
        reply = {"kind": "activation", "count": count, "sample": message.get("sample", False),
                 "prefill": message.get("prefill", False),
                 "worker_profile": {"execution_ns": execution}}
        if message.get("forced_token") is not None:
            reply["forced_token"] = message["forced_token"]
        return reply, result.astype("<f4", copy=False).tobytes()


def prepare_q8(args, *, estimate=False):
    from llama_stage_quantize import write_q8_stage

    parser = argparse.ArgumentParser(description="Convert a verified Qwen3 stage to Q8_0")
    parser.add_argument("stage_root", type=Path)
    parser.add_argument("rank", type=int)
    parser.add_argument("output", type=Path)
    parser.add_argument("limit", type=int)
    options = parser.parse_args(args)
    root = options.stage_root.resolve()
    size = read_json(root / "bundle-manifest.json")["stage_count"]
    if not 0 <= options.rank < size or size < 2:
        parser.error("stage rank outside the bundle")
    manifest, config, directory, index = verify_stage(root, options.rank, size, isolated=True)
    role = "ingress" if options.rank == 0 else "egress" if options.rank == size - 1 else "middle"
    if manifest["role"] != role:
        raise ValueError("native stage role does not match its rank")
    size = write_q8_stage(options.output, directory, index, config, manifest["start_layer"],
                          manifest["end_layer"], role, options.limit, estimate=estimate)
    if estimate:
        print(size)


def main():
    if sys.argv[1:2] in (["--prepare-q8"], ["--estimate-q8"]):
        prepare_q8(sys.argv[2:], estimate=sys.argv[1] == "--estimate-q8")
        return
    if sys.argv[1:] == ["--probe-q8"]:
        import llama_stage_quantize
        if llama_stage_quantize.Q8 and callable(llama_stage_quantize.gguf.quantize):
            print("native_q8_v1")
        return
    parser = argparse.ArgumentParser(description=__doc__)
    if len(sys.argv) == 3 and sys.argv[1] == "--probe-endpoints":
        from tokenizers.decoders import DecodeStream
        from transformers import AutoTokenizer
        library = ct.CDLL(str(Path(sys.argv[2]).resolve()))
        for symbol in ("role", "ingress", "egress"):
            getattr(library, "mesh_stage_" + symbol)
        if DecodeStream and AutoTokenizer:
            print("native_endpoints_v1")
        return
    parser.add_argument("--stage-root", required=True, type=Path)
    parser.add_argument("--stage-index", required=True, type=int)
    parser.add_argument("--library", required=True, type=Path)
    parser.add_argument("--threads", type=int, default=4)
    parser.add_argument("--context-limit", type=int)
    parser.add_argument("--gguf", type=Path)
    parser.add_argument("--socket", required=True, type=Path)
    args = parser.parse_args()
    if not 0 < args.threads <= 256:
        parser.error("--threads must be between 1 and 256")
    with tempfile.TemporaryDirectory(dir=args.socket.parent) as directory:
        stage = Stage(args.stage_root.resolve(), args.stage_index, args.library.resolve(), args.threads, Path(directory), gguf_path=args.gguf)
        if args.context_limit is not None:
            stage.info["context_limit"] = min(stage.info["context_limit"], args.context_limit)
        try:
            probe = Session(stage, {}, 0)
            try:
                payload = np.linspace(-0.2, 0.2, stage.info["hidden"], dtype="<f4").tobytes()
                if stage.rank == 0:
                    _, response = probe.forward({"count": 1, "tokens": [0]}, b"")
                else:
                    _, response = probe.forward({"count": 1}, payload)
                if not np.all(np.isfinite(np.frombuffer(response, dtype="<f4"))):
                    raise RuntimeError("llama.cpp stage produced non-finite activations")
            finally:
                probe.close()
            serve_stage(stage, Session, args.socket)
        finally:
            stage.close()


if __name__ == "__main__":
    main()
