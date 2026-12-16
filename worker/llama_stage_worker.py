"""Serve a Qwen3 middle stage using a native llama.cpp model and Mesh's stage IPC."""

import argparse
import ctypes as ct
from hashlib import sha256
import os
from pathlib import Path
import tempfile
import time

import numpy as np

from llama_stage_weights import write_stage_gguf
from stage_ipc import serve_stage
from stage_layout import read_json, verify_stage


class NativeModel:
    def __init__(self, library, model):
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
        self.handle = self.lib.mesh_stage_load(os.fsencode(model))
        if not self.handle:
            raise RuntimeError("llama.cpp could not load the stage weights")

    def close(self):
        self.lib.mesh_stage_unload(self.handle)


class Stage:
    def __init__(self, root, rank, library, threads, working_dir):
        manifest_path = root / "bundle-manifest.json"
        bundle = read_json(manifest_path)
        size = bundle["stage_count"]
        if not 0 < rank < size - 1:
            raise ValueError("llama.cpp stage workers currently serve middle ranks")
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
        write_stage_gguf(converted, directory, index, config, start, end)
        self.model = NativeModel(library, converted)
        self.rank = rank
        self.last = False

    def close(self):
        self.model.close()


class Session:
    def __init__(self, stage, _request, _seed):
        self.info = stage.info
        self.position = 0
        self.lib = stage.model.lib
        self.handle = self.lib.mesh_stage_open(stage.model.handle, self.info["context_limit"], stage.threads)
        if not self.handle:
            raise RuntimeError("llama.cpp could not allocate the stage KV context")

    def close(self):
        self.lib.mesh_stage_close(self.handle)

    def forward(self, message, payload):
        count = message["count"]
        width = self.info["hidden"]
        if not 0 < count <= 2048 or self.position + count > self.info["context_limit"]:
            raise ValueError("chunk exceeds the stage's token limits")
        if len(payload) != count * width * 4:
            raise ValueError("activation size does not match the stage")
        values = np.asarray(np.frombuffer(payload, dtype="<f4"), dtype=np.float32)
        result = np.empty((count, width), dtype=np.float32)
        started = time.perf_counter_ns()
        rc = self.lib.mesh_stage_forward(self.handle, values, count, result)
        execution = time.perf_counter_ns() - started
        if rc != 0:
            raise RuntimeError(f"llama.cpp residual evaluation failed ({rc})")
        self.position += count
        reply = {"kind": "activation", "count": count, "sample": message.get("sample", False),
                 "prefill": message.get("prefill", False),
                 "worker_profile": {"execution_ns": execution}}
        if message.get("forced_token") is not None:
            reply["forced_token"] = message["forced_token"]
        return reply, result.astype("<f4", copy=False).tobytes()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage-root", required=True, type=Path)
    parser.add_argument("--stage-index", required=True, type=int)
    parser.add_argument("--library", required=True, type=Path)
    parser.add_argument("--threads", type=int, default=4)
    parser.add_argument("--context-limit", type=int)
    parser.add_argument("--socket", required=True, type=Path)
    args = parser.parse_args()
    if not 0 < args.threads <= 256:
        parser.error("--threads must be between 1 and 256")
    with tempfile.TemporaryDirectory(dir=args.socket.parent) as directory:
        stage = Stage(args.stage_root.resolve(), args.stage_index, args.library.resolve(), args.threads, Path(directory))
        if args.context_limit is not None:
            stage.info["context_limit"] = min(stage.info["context_limit"], args.context_limit)
        try:
            probe = Session(stage, {}, 0)
            try:
                payload = np.linspace(-0.2, 0.2, stage.info["hidden"], dtype="<f4").tobytes()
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
