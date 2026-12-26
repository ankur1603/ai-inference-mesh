"""Compare changing MLX decode batches with independent serial sessions."""

from concurrent.futures import ThreadPoolExecutor
from threading import Lock, get_ident
from types import SimpleNamespace
import unittest
from unittest.mock import Mock

import mlx.core as mx
import numpy as np
from mlx_lm.models import llama, qwen3

from decode_queue import DecodeQueue
from mlx_decode import compatible, forward_batch
from peer_stage import Session
from stage_compute import DenseCausalStage
import test_hybrid_stage


def locked_compute():
    lock = Lock()

    def compute(operation, *args):
        with lock:
            return operation(*args)

    return compute


class QueueTest(unittest.TestCase):
    def test_coalescing_and_failure(self):
        queue = DecodeQueue(locked_compute(), lambda jobs: [message for _, message, _ in jobs], 1)
        queue.change_sessions(2)
        with ThreadPoolExecutor(max_workers=2) as pool:
            def send(i):
                return queue.submit(None, i, None)
            self.assertEqual(list(pool.map(send, [2, 5])), [2, 5])
            queue.forward_batch = Mock(side_effect=ValueError("bad batch"))
            pending = [pool.submit(send, i) for i in range(2)]
            for future in pending:
                with self.assertRaisesRegex(ValueError, "bad batch"):
                    future.result(timeout=3)
            self.assertEqual(queue.forward_batch.call_count, 1)
            queue.change_sessions(-1)
            session = Mock()
            session.forward.return_value = "serial"
            self.assertEqual(queue.submit(session, {}, b""), "serial")


class DecodeTest(unittest.TestCase):
    def test_dense(self):
        for module, family in [(qwen3, "qwen3"), (llama, "llama")]:
            mx.random.seed(3)
            args = module.ModelArgs(model_type=family, hidden_size=32, head_dim=8,
                                    num_hidden_layers=2, num_attention_heads=4, num_key_value_heads=2,
                                    intermediate_size=64, vocab_size=64, max_position_embeddings=128,
                                    rms_norm_eps=1e-5, rope_theta=10000, tie_word_embeddings=False)
            self.check_stages([DenseCausalStage(module.Model(args), i, i + 1, i, 2) for i in range(2)], 32)

    def test_threaded_sampling_and_invalid_row(self):
        args = qwen3.ModelArgs(model_type="qwen3", hidden_size=32, head_dim=8,
                               num_hidden_layers=2, num_attention_heads=4, num_key_value_heads=2,
                               intermediate_size=64, vocab_size=64, max_position_embeddings=512,
                               rms_norm_eps=1e-5, rope_theta=10000, tie_word_embeddings=False)
        stage = SimpleNamespace(rank=1, last=True, adapter=DenseCausalStage(qwen3.Model(args), 1, 2, 1, 2),
                                info={"context_limit": 512, "hidden": 32},
                                tokenizer=SimpleNamespace(eos_token_ids=[], detokenizer=Mock(last_segment="")))
        request = {"temperature": 0.7, "max_tokens": 6, "top_p": 1.0}
        serial = [Session(stage, request, i) for i in (17, 33)]
        parallel = [Session(stage, request, i) for i in (17, 33)]
        for i in range(2):
            size = 255 + i
            for s in (serial[i], parallel[i]):
                s.forward(dict(count=size, prefill=True), np.ones((size, 32), "<f4").tobytes())
        queue = DecodeQueue(locked_compute(), Mock(wraps=forward_batch), 1)
        queue.change_sessions(2)
        message = dict(count=1, sample=True)
        data = np.ones(32, "<f4").tobytes()
        with ThreadPoolExecutor(max_workers=2) as pool:
            for _ in range(3):
                expected = [s.forward(message, data)[0]["token"] for s in serial]
                tasks = [pool.submit(queue.submit, s, message, data) for s in parallel]
                self.assertEqual([f.result(timeout=5)[0]["token"] for f in tasks], expected)
            self.assertEqual(queue.forward_batch.call_count, 3)
            bad = pool.submit(queue.submit, parallel[0], message, b"")
            good = pool.submit(queue.submit, parallel[1], message, data)
            with self.assertRaises(ValueError):
                bad.result(timeout=5)
            self.assertEqual(good.result(timeout=5)[0]["token"], serial[1].forward(message, data)[0]["token"])
            self.assertEqual(parallel[0].caches[0].offset, 258)

    def test_quantized_hybrid(self):
        fixture = test_hybrid_stage.HybridStageTest()
        self.addCleanup(fixture.doCleanups)
        fixture.setUp()
        self.check_stages(fixture.stages, 128)

    def check_stages(self, adapters, width):
        payloads = [b""] * 3
        prompts = [[1, 2, 3], [7, 6, 5, 4], [4, 1, 3, 5, 6]]
        for rank, adapter in enumerate(adapters):
            last = rank == len(adapters) - 1
            stage = SimpleNamespace(rank=rank, last=last, adapter=adapter,
                                    info={"context_limit": 128, "hidden": width},
                                    tokenizer=SimpleNamespace(eos_token_ids=[], detokenizer=Mock(last_segment="")))
            generation = {"max_tokens": 8, "temperature": 0, "top_p": 1}
            serial = [Session(stage, generation, i) for i in range(3)]
            batched = [Session(stage, generation, i) for i in range(3)]
            for i, prompt in enumerate(prompts):
                message = dict(count=len(prompt), tokens=prompt, prefill=True)
                serial[i].forward(message, payloads[i])
                _, payloads[i] = batched[i].forward(message, payloads[i])
            self.assertTrue(compatible(batched))
            for indices in ((0, 1), (2, 1), (0, 2, 1), (2, 0)):
                jobs = []
                expected = []
                for i in indices:
                    msg = dict(count=1, sample=True, tokens=[3 + i])
                    data = np.full(width, 0.2 + i, dtype="<f4").tobytes() if rank else b""
                    jobs.append((batched[i], msg, data))
                    expected.append(serial[i].forward(msg, data))
                results = forward_batch(jobs)
                for i, result, (ref, data) in zip(indices, results, expected):
                    if isinstance(result, Exception):
                        raise result
                    reply, actual = result
                    if last:
                        self.assertEqual(reply["token"], ref["token"])
                        self.assertEqual(reply["event"], ref["event"])
                    else:
                        np.testing.assert_allclose(np.frombuffer(actual, "<f4"), np.frombuffer(data, "<f4"),
                                                   atol=1e-4, rtol=1e-4)
                    for a, b in zip(serial[i].caches, batched[i].caches):
                        self.assertEqual(a.offset, b.offset)
                        for x, y in zip(a.state, b.state):
                            self.assertTrue(mx.allclose(x, y, atol=1e-4, rtol=1e-4).item())


class IPCBatchTest(unittest.TestCase):
    def test_pipeline_boundary_replay_and_disconnect(self):
        from contextlib import ExitStack
        import socket
        from threading import BoundedSemaphore, Thread

        from framing import read_frame, write_frame
        from stage_ipc import StageHandler

        with ExitStack() as stack:
            executor = stack.enter_context(ThreadPoolExecutor(max_workers=1))
            compute_thread = executor.submit(get_ident).result()

            def compute(operation, *args):
                return executor.submit(operation, *args).result()

            class TestSession:
                def __init__(session, stage, request, seed):
                    self.assertEqual(get_ident(), compute_thread)
                    session.token = seed

                def forward(session, message, payload):
                    self.assertEqual(get_ident(), compute_thread)
                    return {"kind": "result", "token": session.token}, b""

                def close(session):
                    self.assertEqual(get_ident(), compute_thread)

            def batched(rows):
                self.assertEqual(get_ident(), compute_thread)
                return [({"kind": "result", "token": s.token, "batched": True}, b"") for s, _, _ in rows]

            server = SimpleNamespace(compute=compute, session_factory=TestSession, stage=None, token=None,
                                     slots=BoundedSemaphore(2), decode_queue=DecodeQueue(compute, batched, 0.5))

            def connect(seed):
                client, peer = socket.socketpair()
                stack.enter_context(peer)
                stack.enter_context(client)
                client.settimeout(3)
                thread = Thread(target=StageHandler, args=(peer, None, server), daemon=True)
                thread.start()
                stream = stack.enter_context(client.makefile("rwb", buffering=0))
                write_frame(stream, {"kind": "begin", "generation": {}, "seed": seed})
                self.assertEqual(read_frame(stream)[0]["kind"], "ready")
                return stream, client, thread

            a, sock, handler = connect(19)
            b, _, _ = connect(23)
            step = dict(kind="forward", count=1, sample=True)
            for flags in (dict(prefill=True), dict(forced_token=0)):
                write_frame(a, {**step, **flags})
                self.assertNotIn("batched", read_frame(a)[0])
            for stream in (a, b):
                write_frame(stream, step)
            for stream, token in ((a, 19), (b, 23)):
                reply, _ = read_frame(stream)
                self.assertTrue(reply["batched"])
                self.assertEqual(reply["token"], token)
            sock.shutdown(socket.SHUT_RDWR)
            handler.join(timeout=2)
            self.assertFalse(handler.is_alive())
            write_frame(b, step)
            self.assertNotIn("batched", read_frame(b)[0])
            c, _, _ = connect(31)
            for stream in (c, b):
                write_frame(stream, step)
            for stream, token in ((c, 31), (b, 23)):
                reply, _ = read_frame(stream)
                self.assertTrue(reply["batched"])
                self.assertEqual(reply["token"], token)
                write_frame(stream, {"kind": "end"})
                self.assertEqual(read_frame(stream)[0]["kind"], "ended")
