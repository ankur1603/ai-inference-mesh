"""Test a local bundle without starting the saved cluster or changing login items."""
import errno
import os
import select
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

app = Path(sys.argv[1]).resolve(strict=True)
runtime = app / "Contents/Resources/runtime"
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
            finally:
                proc.terminate()
                proc.wait(timeout=15)
            print("Portal start and shutdown passed", attempt + 1, addr)
subprocess.run(["codesign", "--verify", "--strict", app], check=True)
