"""Private IPC for independently served model stages."""

import hmac
import os
import secrets
import socketserver
import sys
from threading import BoundedSemaphore, Lock

from decode_queue import DecodeQueue
from framing import read_frame, write_frame


class StageHandler(socketserver.StreamRequestHandler):
    def handle(self):
        session = None
        queue = self.server.decode_queue
        admitted = False
        ending = False
        try:
            if self.server.token is not None:
                self.connection.settimeout(3)
                if not hmac.compare_digest(self.rfile.read(len(self.server.token)), self.server.token):
                    return
                self.connection.settimeout(None)
            message, _ = read_frame(self.rfile)
            if not message:
                return
            if message["kind"] == "info":
                write_frame(self.wfile, {"kind": "info", "stage": self.server.stage.info,
                                         "session_limit": self.server.session_limit})
                return
            if message["kind"] != "begin":
                raise ValueError("expected a stage session")
            admitted = self.server.slots.acquire(blocking=False)
            if not admitted:
                write_frame(self.wfile, {"kind": "busy"})
                return
            if queue:
                queue.change_sessions(1)
            session = self.server.compute(self.server.session_factory, self.server.stage,
                                          message["generation"], message.get("seed", 0))
            write_frame(self.wfile, {"kind": "ready"})
            while True:
                message, payload = read_frame(self.rfile)
                if message is None:
                    return
                if message["kind"] == "end" and not payload:
                    ending = True
                    break
                if (queue and message["kind"] == "forward" and message.get("count") == 1
                        and message.get("sample") and not message.get("prefill")
                        and message.get("forced_token") is None):
                    reply, activation = queue.submit(session, message, payload)
                else:
                    reply, activation = self.server.compute(self.execute, session, message, payload)
                write_frame(self.wfile, reply, activation)
        except (BrokenPipeError, ConnectionResetError, EOFError):
            return
        except Exception as error:
            print(f"Stage operation failed: {error}", file=sys.stderr)
            try:
                write_frame(self.wfile, {"kind": "error", "error": "stage operation failed"})
            except (BrokenPipeError, ConnectionResetError):
                pass
        finally:
            if admitted:
                try:
                    close = getattr(session, "close", None)
                    if close is not None:
                        self.server.compute(close)
                finally:
                    if queue:
                        queue.change_sessions(-1)
                    self.server.slots.release()
        if ending:
            try:
                write_frame(self.wfile, {"kind": "ended"})
            except (BrokenPipeError, ConnectionResetError):
                pass

    @staticmethod
    def execute(session, message, payload):
        if message["kind"] == "tokenize":
            return {"kind": "tokens", "tokens": session.tokenize(message["messages"])}, b""
        if message["kind"] == "forward":
            return session.forward(message, payload)
        if message["kind"] == "resume" and not payload:
            session.resume(message["position"], message.get("token", 0))
            return {"kind": "restored"}, b""
        if message["kind"] in ("prefix_save", "prefix_load") and not payload:
            return {"kind": "prefix_ready" if session.prompt_prefix(message) else "prefix_miss"}, b""
        if message["kind"] == "prefix_size" and not payload:
            return {"kind": "prefix_size",
                    "artifact_bytes": session.prompt_prefix_size(message["position"])}, b""
        raise ValueError("unknown stage operation")


def serve_stage(stage, session_factory, socket_path, *, max_sessions=8, compute=None):
    windows = os.name == "nt"
    if windows:
        server = socketserver.ThreadingTCPServer(("127.0.0.1", 0), StageHandler)
    else:
        server = socketserver.ThreadingUnixStreamServer(str(socket_path), StageHandler)
    with server:
        server.daemon_threads = True
        server.session_limit = max(1, min(max_sessions, int(os.environ.get("MESH_STAGE_RESERVED_SESSIONS", "1"))))
        server.slots = BoundedSemaphore(server.session_limit)
        if compute is None:
            lock = Lock()

            def compute(operation, *args):
                with lock:
                    return operation(*args)

        server.compute = compute
        server.decode_queue = None
        batch = getattr(session_factory, "forward_batch", None)
        if batch and server.session_limit > 1:
            wait = int(os.environ.get("MESH_DECODE_BATCH_WAIT_US", "400"))
            if not 0 <= wait <= 10000:
                raise ValueError("MESH_DECODE_BATCH_WAIT_US must be between 0 and 10000")
            if wait:
                server.decode_queue = DecodeQueue(server.compute, batch, wait / 1_000_000)
        server.token = None
        server.stage = stage
        server.session_factory = session_factory
        if windows:
            server.token = secrets.token_bytes(32)
            pending = socket_path.with_suffix(".tmp")
            pending.write_text(f"{server.server_address[1]} {server.token.hex()}", encoding="ascii")
            pending.replace(socket_path)
        server.serve_forever()
