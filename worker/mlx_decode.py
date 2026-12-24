"""One MLX decode pass across independently admitted stage sessions."""

from time import perf_counter_ns

import mlx.core as mx
import numpy as np
from mlx_lm.models.cache import ArraysCache, KVCache

from telemetry import StageSample


class AttentionRows:
    """Keep the original growable caches. Pad only the attention inputs."""

    def __init__(self, rows):
        self.rows = rows
        self.lengths = [row.offset + 1 for row in rows]
        self.width = max(self.lengths)
        self.offset = mx.array([row.offset for row in rows])

    def make_mask(self, count, **kwargs):
        if min(self.lengths) == self.width:
            return None
        return mx.arange(self.width)[None, None, None, :] < mx.array(self.lengths)[:, None, None, None]

    def update_and_fetch(self, keys, values):
        parts = []
        for i, row in enumerate(self.rows):
            pair = row.update_and_fetch(keys[i:i+1], values[i:i+1])
            pad = self.width - self.lengths[i]
            if pad:
                pair = tuple(mx.pad(v, [(0, 0), (0, 0), (0, pad), (0, 0)]) for v in pair)
            parts.append(pair)
        return tuple(mx.concatenate(items, axis=0) for items in zip(*parts))


def compatible(sessions):
    offsets = [s.caches[0].offset for s in sessions]
    # Bound padding for dissimilar contexts. Admission already reserves space
    # for KV growth, but a very long row must not inflate every other row.
    if min(offsets) < 1 or max(offsets) > min(offsets) * 2:
        return False
    for rows in zip(*(s.caches for s in sessions), strict=True):
        if any(type(c) is not type(rows[0]) or c.offset != pos for c, pos in zip(rows, offsets)):
            return False
        if type(rows[0]) is KVCache:
            if sum(c.nbytes for c in rows) > 32 << 20:
                return False
        elif type(rows[0]) is not ArraysCache:
            return False
    return True


def decode_hidden(adapter, hidden, sessions):
    caches = []
    recurrent = []
    for rows in zip(*(s.caches for s in sessions), strict=True):
        if type(rows[0]) is KVCache:
            caches.append(AttentionRows(rows))
        else:
            merged = ArraysCache.merge(rows)
            merged.offset = 0  # The adapter tracks sequence positions on individual rows.
            recurrent.append((rows, merged))
            caches.append(merged)
    hidden = adapter.forward(mx.concatenate(hidden, axis=0), caches)
    mx.eval(hidden, [cache.state for _, cache in recurrent])
    for rows, merged in recurrent:
        for i, row in enumerate(rows):
            # A slice can retain the entire batch after other sessions exit.
            row.state = [mx.take(value, mx.array([i]), axis=0) for value in merged.state]
            row.offset += 1
    if recurrent:
        mx.eval([row.state for rows, _ in recurrent for row in rows])
    return hidden


def forward_batch(jobs):
    results = [None] * len(jobs)
    valid = []
    for i, (session, message, payload) in enumerate(jobs):
        profile = StageSample()
        try:
            hidden = session.input_hidden(message, payload, profile)
        except Exception as exc:
            results[i] = exc
            continue
        valid.append((i, session, message, profile, hidden))
    sessions = [row[1] for row in valid]
    if len(valid) < 2 or not compatible(sessions):
        for i, session, message, _, _ in valid:
            try:
                results[i] = session.forward(message, jobs[i][2])
            except Exception as exc:
                results[i] = exc
        return results

    started = perf_counter_ns()
    stage = sessions[0].stage
    hidden = decode_hidden(stage.adapter, [row[4] for row in valid], sessions)
    if not stage.last:
        hidden = hidden.astype(mx.float32)
        mx.eval(hidden)
    elapsed = perf_counter_ns() - started
    for row, (index, session, message, profile, _) in enumerate(valid):
        try:
            profile.values["execution_ns"] = elapsed
            if stage.last:
                start = perf_counter_ns()
                token = session.sample(hidden[row:row+1])
                profile.values["execution_ns"] += perf_counter_ns() - start
                results[index] = session.finish_token(message, token, profile)
            else:
                with profile.measure("tensor_output_ns"):
                    data = np.asarray(hidden[row:row+1], dtype="<f4").tobytes()
                reply = {"kind": "activation", "count": 1, "sample": True, "prefill": False}
                results[index] = profile.reply(reply, session.caches), data
        except Exception as exc:
            results[index] = exc
    return results
