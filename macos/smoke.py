"""Test a local bundle without starting the saved cluster or changing login items."""
import argparse
import errno
import os
import select
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import urllib.request

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("app", type=Path)
parser.add_argument("--require-wireguard", action="store_true",
                    help="verify the bundled companion and automatic WireGuard setup")
parser.add_argument("--require-mlx", action="store_true",
                    help="run a GPU calculation with the bundled Python and MLX")
args = parser.parse_args()
app = args.app.resolve(strict=True)
runtime = app / "Contents/Resources/runtime"
if args.require_wireguard:
    companion = runtime / "mesh-vpn"
    if not companion.is_file() or not os.access(companion, os.X_OK):
        raise RuntimeError("The app is missing an executable bundled mesh-vpn companion")
    subprocess.run([companion, "bootstrap", "request", "-h"], check=True, capture_output=True)
if args.require_mlx:
    subprocess.run([runtime / "python/bin/python3", "-I", "-B", "-c",
                    "import mlx.core as mx; import mlx_lm; "
                    "x = mx.arange(16, dtype=mx.float32, stream=mx.gpu); "
                    "result = mx.sum(x*x, stream=mx.gpu).item(); "
                    "assert result == 1240, result"], check=True)
    print("Bundled MLX Metal execution passed")
with tempfile.TemporaryDirectory() as data:
    env = dict(os.environ, MESH_DATA_DIR=data, PYTHONDONTWRITEBYTECODE="1", PYTHONNOUSERSITE="1")
    env.pop("MESH_RUNTIME_CONFIG", None)
    with socket.socket() as busy:
        try:
            busy.bind(("127.0.0.1", 8086))
            busy.listen()
        except OSError as error:
            if error.errno != errno.EADDRINUSE:
                raise
        for attempt in range(2):
            proc = subprocess.Popen([runtime / "mesh", "portal", "-print-port"], cwd=runtime,
                                    env=env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
            try:
                if not select.select([proc.stdout], [], [], 20)[0]:
                    raise RuntimeError("No port received")
                port = int(proc.stdout.readline())
                if port == 8086 or not 0 < port <= 65535:
                    raise RuntimeError(f"Invalid fallback port {port}")
                addr = f"127.0.0.1:{port}"
                for _ in range(60):
                    if proc.poll() is not None:
                        raise RuntimeError(f"Portal exited with {proc.returncode}")
                    try:
                        with urllib.request.urlopen(f"http://{addr}/", timeout=2) as response:
                            if response.status == 200:
                                break
                    except OSError:
                        pass
                    time.sleep(0.25)
                else:
                    raise RuntimeError("Portal did not start")
                if args.require_wireguard:
                    with urllib.request.urlopen(f"http://{addr}/create", timeout=5) as response:
                        if b'<option value="managed"' not in response.read():
                            raise RuntimeError("The portal did not offer automatic WireGuard setup")
            finally:
                proc.terminate()
                proc.wait(timeout=15)
            print("Portal start and shutdown passed", attempt + 1, addr)
if args.require_wireguard:
    print("Bundled WireGuard companion and automatic setup passed")
subprocess.run(["codesign", "--verify", "--strict", app], check=True)
