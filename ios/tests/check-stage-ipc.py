"""Exercise the Swift middle-stage session with Mesh's Python frame codec."""
from contextlib import contextmanager
from pathlib import Path
from struct import pack
import argparse
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "worker"))
from framing import read_frame, write_frame


@contextmanager
def stage(binary, artifact):
    with subprocess.Popen([binary, artifact, "--ipc"],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
        def call(kind, payload=b"", **fields):
            write_frame(proc.stdin, dict(kind=kind, **fields), payload)
            proc.stdin.flush()
            return read_frame(proc.stdout)
        try:
            yield call
        finally:
            proc.stdin.close()
            try:
                assert proc.wait(timeout=10) == 0
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise


parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("binary")
parser.add_argument("model")
parser.add_argument("--width", type=int, required=True, help="activation width printed by StageSmoke")
args = parser.parse_args()
binary, model, width = args.binary, args.model, args.width
if not 1 <= width <= 8192:
    parser.error("width must be between 1 and 8192")
activation = pack(f"<{width}f", *(0.125 for _ in range(width)))
with stage(binary, model) as first, stage(binary, model) as second:
    for call in (first, second):
        assert call("begin", generation={"max_tokens": 4})[0]["kind"] == "ready"
    header, output = first("forward", activation, count=1, prefill=True, sample=False)
    assert header["kind"] == "activation" and header["prefill"] and not header["sample"]
    assert len(output) == len(activation) and output != activation
    next_header, next_output = first("forward", activation, count=1, sample=True, forced_token=42)
    assert next_header["sample"] and next_header["forced_token"] == 42 and next_output != output
    assert second("forward", activation, count=1)[1] == output
    assert first("end")[0]["kind"] == "ended"
    assert second("end")[0]["kind"] == "ended"

with stage(binary, model) as call:
    assert call("forward", activation, count=1)[0]["kind"] == "error"

with stage(binary, model) as call:
    assert call("begin")[0]["kind"] == "ready"
    assert call("forward", activation[:-1], count=1)[0]["kind"] == "error"

print("Swift/Python stage IPC passed · prefill, decode, replay metadata, independent sessions and invalid frames")
