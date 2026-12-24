"""Control a temporary fixture owner and wait for the simulator status."""
import select
import subprocess
from time import monotonic, sleep

def wait_for_state(fixture, state, timeout=20):
    deadline = monotonic() + timeout
    status = fixture / "status"
    error = fixture / "error"
    while monotonic() < deadline:
        if error.exists():
            raise RuntimeError(error.read_text())
        if status.exists() and status.read_text() == state:
            return
        sleep(0.1)
    raise TimeoutError(f"Simulator did not report {state}")


def stop_owner(proc):
    if proc.poll() is None:
        proc.stdin.write("stop\n")
        proc.stdin.flush()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)


def owner_line(proc, timeout=10):
    if not select.select([proc.stdout], [], [], timeout)[0]:
        raise TimeoutError("Enrollment owner did not respond")
    return proc.stdout.readline().strip()
