"""Check hybrid stages against an unsplit local MLX-LM text model."""

import json
import os
import socket
import subprocess
import sys
import time
from contextlib import ExitStack
from hashlib import sha256
from dataclasses import asdict
import tempfile
import unittest
from pathlib import Path

import mlx.core as mx
import mlx.nn as nn
import numpy as np
from mlx.utils import tree_flatten
from mlx_lm.models.cache import load_prompt_cache, save_prompt_cache
from mlx_lm.models.qwen3_5 import TextModel, TextModelArgs

from framing import read_frame, write_frame
from stage_bundle import load_stage
from stage_checkpoint import load_checkpoint, save_checkpoint


class HybridStageTest(unittest.TestCase):
    def setUp(self):
        args = TextModelArgs(
            model_type="qwen3_5_text", hidden_size=128, intermediate_size=128,
            num_hidden_layers=4, num_attention_heads=2, head_dim=64,
            num_key_value_heads=1, vocab_size=128, full_attention_interval=2,
            linear_num_key_heads=1, linear_num_value_heads=2,
            linear_key_head_dim=32, linear_value_head_dim=32,
        )

        def make_model():
            model = TextModel(args)
            nn.quantize(model, group_size=32, bits=4,
                        class_predicate=lambda _, m: isinstance(m, (nn.Linear, nn.Embedding)))
            model.eval()
            return model

        mx.random.seed(42)
        whole = make_model()
        weights = dict(tree_flatten(whole.parameters()))
        assigned = set()
        stages = []
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        ranges = ((0, 1), (1, 2), (2, 4))
        partitions = [dict(stage=i, start_layer=a, end_layer=b, role=role)
                      for i, ((a, b), role) in enumerate(zip(ranges, ("ingress", "middle", "egress")))]
        (root / "bundle-manifest.json").write_text(json.dumps(
            dict(stage_count=3, layer_count=4, stages=partitions)))
        config = dict(model_type="qwen3_5", text_config=asdict(args),
                      quantization=dict(bits=4, group_size=32))
        identities = []
        for rank, (start, end) in enumerate(ranges):
            directory = root / f"stage-{rank:03d}"
            directory.mkdir()
            (directory / "config.json").write_text(json.dumps(config))
            selected = {}
            for name, value in weights.items():
                if name.startswith("model.layers."):
                    if not start <= int(name.split(".")[2]) < end:
                        continue
                elif rank != (0 if name.startswith("model.embed_tokens.") else 2):
                    continue
                self.assertNotIn(name, assigned)
                assigned.add(name)
                selected["language_model." + name] = value
            shard = directory / "model.safetensors"
            mx.save_safetensors(str(shard), selected)
            record = dict(name=shard.name, bytes=shard.stat().st_size,
                          sha256=sha256(shard.read_bytes()).hexdigest())
            (directory / "partition.json").write_text(json.dumps(dict(
                **partitions[rank], stage_count=3, files=[record], runtime_tensor_names=list(selected))))
            (directory / "runtime.safetensors.index.json").write_text(json.dumps(
                dict(weight_map=dict.fromkeys(selected, shard.name))))
            with self.assertRaisesRegex(ValueError, "supported built-in full-attention"):
                load_stage(root, rank, 3, isolated=True)
            stage, text, _, _, _, identity = load_stage(root, rank, 3, isolated=True, allow_hybrid=True)
            self.assertEqual(text["hidden_size"], 128)
            stages.append(stage)
            identities.append(identity)
        self.assertEqual(assigned, set(weights))
        self.root, self.whole, self.stages, self.identities = root, whole, stages, identities

    def test_prefill_and_decode(self):
        root, whole, stages, identities = self.root, self.whole, self.stages, self.identities
        whole_cache = whole.make_cache()
        caches = [s.new_caches() for s in stages]
        for step, tokens in enumerate(([1, 4, 8], [16, 2], [5], [7])):
            expected = whole(mx.array([tokens]), cache=whole_cache)
            hidden = stages[0].embed(tokens)
            for stage, cache in zip(stages, caches, strict=True):
                hidden = stage.forward(hidden, cache)
            actual = stages[-1].model.lm_head(stages[-1].backbone.norm(hidden))
            self.assertTrue(mx.allclose(actual, expected, atol=1e-5, rtol=1e-5).item())
            for reference, local in zip(whole_cache, sum(caches, []), strict=True):
                for a, b in zip(reference.state, local.state, strict=True):
                    self.assertTrue(mx.allclose(a, b, atol=1e-5, rtol=1e-5).item())

            if step == 1:
                for rank, stage_cache in enumerate(caches):
                    path = root / f"checkpoint-{rank}.safetensors"
                    identity = identities[rank]
                    with self.assertRaisesRegex(ValueError, "position"):
                        save_checkpoint(path, stage_cache, identity, 4, 1, 42)
                    save_checkpoint(path, stage_cache, identity, 5, 1, 42)
                    with self.assertRaisesRegex(ValueError, "belong"):
                        load_checkpoint(path, "wrong-stage", 5, stages[rank], True)
                    restored, token, seed = load_checkpoint(path, identity, 5, stages[rank], True)
                    self.assertEqual((token, seed), (1, 42))
                    self.assertTrue(all(c.offset == 5 for c in restored))
                    caches[rank] = restored
                    if rank == 0:
                        broken, metadata = load_prompt_cache(str(path), return_metadata=True)
                        broken[0][0] = broken[0][0][:, :1, :]
                        path = root / "corrupt.safetensors"
                        save_prompt_cache(str(path), broken, metadata=metadata)
                        with self.assertRaisesRegex(ValueError, "recurrent state"):
                            load_checkpoint(path, identity, 5, stages[rank], True)

    def test_three_worker_processes(self):
        from tokenizers import Tokenizer, models
        from transformers import PreTrainedTokenizerFast

        tokenizer = PreTrainedTokenizerFast(
            tokenizer_object=Tokenizer(models.WordLevel({str(i): i for i in range(128)}, unk_token="0")),
            unk_token="0", eos_token="127", chat_template="{{ messages[0]['content'] }}",
        )
        for rank in (0, 2):
            tokenizer.save_pretrained(self.root / f"stage-{rank:03d}")

        def request(stream, message, payload=b""):
            write_frame(stream, message, payload)
            stream.flush()
            return read_frame(stream)

        def stop(process):
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()

        with ExitStack() as stack:
            def connect(address):
                sock = stack.enter_context(socket.socket(socket.AF_UNIX))
                sock.settimeout(10)
                sock.connect(str(address))
                return stack.enter_context(sock.makefile("rwb"))

            streams = []
            for rank in range(3):
                address = str(self.root / f"{rank}.sock")
                process = subprocess.Popen([
                    sys.executable, str(Path(__file__).with_name("mlx_worker.py")),
                    "--stage-root", str(self.root), "--stage-index", str(rank),
                    "--hybrid-text", "--context-limit", "8192", "--socket", address,
                ], env=dict(os.environ, MESH_STAGE_RESERVED_SESSIONS="2", MESH_DECODE_BATCH_WAIT_US="10000"))
                stack.callback(stop, process)
                deadline = time.monotonic() + 20
                while not Path(address).exists():
                    if process.poll() is not None or time.monotonic() >= deadline:
                        self.fail(f"stage {rank} did not start")
                    time.sleep(0.05)

                info, _ = request(connect(address), {"kind": "info"})
                self.assertEqual(info["stage"]["context_limit"], 8192)
                stream = connect(address)
                ready, _ = request(stream, dict(kind="begin", generation=dict(
                    max_tokens=4, temperature=0, top_p=1)))
                self.assertEqual(ready["kind"], "ready")
                streams.append(stream)

            result, _ = request(streams[0], dict(kind="tokenize", messages=[dict(role="user", content="5")]))
            self.assertEqual(result["tokens"], [5])
            reference_cache = self.whole.make_cache()
            prefix = [1, 4, 8]
            self.whole(mx.array([prefix]), cache=reference_cache)
            frame = dict(tokens=prefix, count=len(prefix), sample=False)
            payload = b""
            for stream in streams:
                frame["kind"] = "forward"
                frame, payload = request(stream, frame, payload)
            for rank, stream in enumerate(streams):
                path = self.root / f"prefix-{rank}.safetensors"
                info, _ = request(stream, dict(kind="prefix_size", position=len(prefix)))
                self.assertEqual(info["kind"], "prefix_size")
                self.assertGreater(info["artifact_bytes"], 0)
                save = dict(kind="prefix_save", text=str(path), position=len(prefix))
                self.assertEqual(request(stream, dict(save, artifact_bytes=1))[0]["kind"], "prefix_miss")
                self.assertFalse(path.exists())
                self.assertEqual(request(stream, dict(save, artifact_bytes=info["artifact_bytes"]))[0]["kind"],
                                 "prefix_ready")
                self.assertEqual(request(stream, {"kind": "end"})[0]["kind"], "ended")
                resumed = connect(self.root / f"{rank}.sock")
                self.assertEqual(request(resumed, dict(kind="begin", generation=dict(
                    max_tokens=4, temperature=0, top_p=1)))[0]["kind"], "ready")
                self.assertEqual(request(resumed, dict(kind="prefix_load", text=str(path), position=2))[0]["kind"],
                                 "prefix_miss")
                self.assertEqual(request(resumed, dict(kind="prefix_load", text=str(path), position=len(prefix)))[0]["kind"],
                                 "prefix_ready")
                streams[rank] = resumed
            for tokens in ([5], [7]):
                logits = self.whole(mx.array([tokens]), cache=reference_cache)
                expected = int(mx.argmax(logits[:, -1, :], axis=-1).item())
                frame = dict(tokens=tokens, count=len(tokens), sample=True)
                payload = b""
                for stream in streams:
                    frame["kind"] = "forward"
                    frame, payload = request(stream, frame, payload)
                self.assertEqual(frame["token"], expected)
            for stream in streams:
                self.assertEqual(request(stream, {"kind": "end"})[0]["kind"], "ended")

            # Independent ingress sessions must remain valid when different
            # socket handlers lead successive batches of recurrent MLX state.
            from peer_stage import Session
            from types import SimpleNamespace

            ingress = SimpleNamespace(rank=0, last=False, adapter=self.stages[0],
                                      info={"hidden": 128, "context_limit": 8192})
            generation = dict(max_tokens=8, temperature=0, top_p=1)
            reference = [Session(ingress, generation, i) for i in range(2)]
            clients = [connect(self.root / "0.sock") for _ in reference]
            for i, client in enumerate(clients):
                self.assertEqual(request(client, dict(kind="begin", generation=generation))[0]["kind"], "ready")
                warmup = dict(kind="forward", tokens=[1, 2, 3, 4][:3 + i], count=3 + i, prefill=True)
                self.assertEqual(request(client, warmup)[0]["kind"], "activation")
                reference[i].forward(warmup, b"")
            for step in range(8):
                frames = [dict(kind="forward", tokens=[step + 5 + i], count=1, sample=True) for i in range(2)]
                for i in (step % 2, 1 - step % 2):
                    write_frame(clients[i], frames[i])
                    clients[i].flush()
                for client, session, frame in zip(clients, reference, frames, strict=True):
                    reply, payload = read_frame(client)
                    self.assertEqual(reply["kind"], "activation")
                    _, expected = session.forward(frame, b"")
                    np.testing.assert_allclose(np.frombuffer(payload, "<f4"), np.frombuffer(expected, "<f4"),
                                               atol=5e-3, rtol=5e-3)
            for client in clients:
                self.assertEqual(request(client, {"kind": "end"})[0]["kind"], "ended")
