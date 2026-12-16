"""Frame codec shared by the private MLX worker sockets."""

import json
import struct

MAX_HEADER = 2 << 20
MAX_PAYLOAD = 64 << 20


def read_frame(stream):
    prefix = stream.read(4)
    if not prefix:
        return None, b""
    size = struct.unpack("!I", prefix)[0]
    if not 0 < size <= MAX_HEADER:
        raise ValueError("invalid frame header size")
    data = stream.read(size)
    if len(data) != size:
        raise EOFError("incomplete frame header")
    message = json.loads(data)
    count = message.get("payload_bytes", 0)
    if not 0 <= count <= MAX_PAYLOAD:
        raise ValueError("invalid frame payload size")
    payload = stream.read(count)
    if len(payload) != count:
        raise EOFError("incomplete frame payload")
    return message, payload


def write_frame(stream, message, payload=b""):
    header = json.dumps({**message, "payload_bytes": len(payload)}, ensure_ascii=False).encode()
    if len(header) > MAX_HEADER or len(payload) > MAX_PAYLOAD:
        raise ValueError("frame exceeds transport limits")
    stream.write(struct.pack("!I", len(header)))
    stream.write(header)
    if payload:
        stream.write(payload)
