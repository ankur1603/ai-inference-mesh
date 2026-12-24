"""Coalesce one ready decode step per admitted session, without a background thread."""

from concurrent.futures import Future
from threading import Condition


class DecodeQueue:
    def __init__(self, compute, forward_batch, wait):
        self.compute = compute
        self.forward_batch = forward_batch
        self.wait = wait
        self.condition = Condition()
        self.active = 0
        self.pending = []

    def change_sessions(self, delta):
        with self.condition:
            self.active += delta
            self.condition.notify_all()

    def submit(self, session, message, payload):
        future = Future()
        with self.condition:
            leader = not self.pending
            self.pending.append((future, (session, message, payload)))
            self.condition.notify_all()
            if leader:
                self.condition.wait_for(lambda: len(self.pending) >= self.active, timeout=self.wait)
                group, self.pending = self.pending, []

        if leader:
            # A handler cannot submit its next token until it gets this result.
            # The existing session semaphore therefore bounds all waiting work.
            try:
                with self.compute:
                    rows = [row for _, row in group]
                    if len(rows) == 1:
                        results = [session.forward(message, payload)]
                    else:
                        results = self.forward_batch(rows)
                    if len(results) != len(rows):
                        raise RuntimeError("missing decode result")
            except Exception as exc:
                # Never replay a failed forward: caches may already have advanced.
                for waiter, _ in group:
                    waiter.set_exception(exc)
            else:
                for (waiter, _), result in zip(group, results):
                    if isinstance(result, Exception):
                        waiter.set_exception(result)
                    else:
                        waiter.set_result(result)
        return future.result()
