"""Check the verified Swift import path with an existing local GGUF fixture."""
import argparse
from hashlib import file_digest, sha256
import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("binary", type=Path)
parser.add_argument("model", type=Path)
parser.add_argument("--width", type=int, required=True)
args = parser.parse_args()
model = args.model.resolve(strict=True)
with model.open("rb") as stream:
    digest = file_digest(stream, "sha256").hexdigest()
fixture = {
    "version": 1, "name": model.name, "bytes": model.stat().st_size,
    "sha256": digest, "bundle": "a" * 64, "config": "b" * 64,
    "rank": 1, "stages": 3, "start": 1, "end": 2, "layers": 3,
    "hidden": args.width, "context_limit": 128,
}

with TemporaryDirectory() as temporary:
    directory = Path(temporary)
    manifest = directory / "stage.mesh-stage.json"

    def check(file, metadata, expected, success=False):
        manifest.write_text(json.dumps(metadata), encoding="utf-8")
        result = subprocess.run([args.binary.resolve(), file, "--verify-import", manifest],
                                capture_output=True, text=True, timeout=30)
        assert (result.returncode == 0) == success, result.stderr
        assert expected in (result.stdout if success else result.stderr), result.stderr

    check(model, fixture, "Processed 2 tokens", success=True)
    check(model, dict(fixture, rank=0), "supported Mesh middle stage")
    check(model.with_name("wrong.gguf"), fixture, "named in the stage manifest")
    check(model, dict(fixture, hidden=args.width + 1), "width differs")

    broken = directory / model.name
    broken.write_bytes(b"not a model")
    check(broken, fixture, "size or checksum differs")
    bad_digest = sha256(b"different!").hexdigest()
    check(broken, dict(fixture, bytes=broken.stat().st_size, sha256=bad_digest), "size or checksum differs")
    check(broken, dict(fixture, bytes=1, sha256=sha256(b"n").hexdigest()), "size or checksum differs")

print("Verified iOS import passed · valid GGUF, invalid rank, wrong file, wrong width and corrupted size or digest")
