"""Capture timings and allocation sizes for one private stage IPC reply."""

from contextlib import contextmanager
from time import perf_counter_ns


class StageSample:
    def __init__(self):
        self.values = {}

    @contextmanager
    def measure(self, operation):
        start = perf_counter_ns()
        try:
            yield
        finally:
            self.values[operation] = perf_counter_ns() - start

    def reply(self, message, caches):
        self.values["kv_bytes"] = sum(cache.nbytes for cache in caches)
        message["worker_profile"] = self.values
        return message
