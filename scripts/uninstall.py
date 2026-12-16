#!/usr/bin/env python3
"""Remove the local Mesh installation or one cluster profile."""

import argparse
from contextlib import ExitStack, contextmanager
import errno
import json
import os
from pathlib import Path
import shutil
import stat
import sys

ROOT = Path(__file__).resolve().parents[1]
RUNTIME = ROOT / ".mesh-runtime"
RUNTIME_DIRS = ("mlx", "llama", "llama-build", "llama-src", "native")
STATE_MARKERS = {"cluster.json", "demo.json", "enrollment.json", "joined.json", "portal-owner.json"}
LOCK_NAMES = {".launcher.lock", ".device-portal.lock", ".join-portal.lock", ".relay.lock",
              ".issuer.lock", ".setup.lock", "host.lock"}

sys.path.insert(0, str(ROOT / "scripts/cluster-portal"))
from data_paths import data_root
from observability import clean_observability

DATA_ROOT = data_root()
PORTAL = DATA_ROOT / "portal"
DEMO = DATA_ROOT / "cluster"
DEVICE = DATA_ROOT / "device"


def existing_dir(path):
    path = path.expanduser().absolute()
    try:
        info = path.lstat()
    except FileNotFoundError:
        return None
    junction = os.name == "nt" and info.st_reparse_tag == stat.IO_REPARSE_TAG_MOUNT_POINT
    if stat.S_ISLNK(info.st_mode) or junction:
        raise ValueError(f"Use the actual Mesh directory instead of the link at {path}")
    if not stat.S_ISDIR(info.st_mode):
        raise ValueError(f"Expected a Mesh directory at {path}")
    path = path.resolve()
    protected = (ROOT, Path.home().resolve(), Path.cwd().resolve())
    if any(path == parent or path in parent.parents for parent in protected) or (path / ".git").exists():
        raise ValueError(f"Refusing to remove the parent or source directory {path}")
    return path


def contains_marker(path, markers):
    return any((path / name).is_file() and not (path / name).is_symlink() for name in markers)


def state_directory(path):
    path = existing_dir(path)
    if path and not (
        contains_marker(path, STATE_MARKERS)
        or contains_marker(path, {".device-portal.lock", ".join-portal.lock", ".relay.lock"})
        or contains_marker(path / "owner", STATE_MARKERS)
        or contains_marker(path / "joined", STATE_MARKERS)
    ):
        raise ValueError(f"No Mesh profile markers found in {path}. Use a dedicated Mesh state directory.")
    return path


def cache_directory():
    if sys.platform == "darwin":
        base = Path.home() / "Library/Caches"
    elif os.name == "nt":
        value = os.environ.get("LOCALAPPDATA")
        if not value:
            return None
        base = Path(value)
    else:
        value = os.environ.get("XDG_CACHE_HOME")
        base = Path(value) if value else Path.home() / ".cache"
    return existing_dir(base / "mlx-mesh")


def runtime_directory(path):
    path = existing_dir(path)
    if path and path != RUNTIME:
        if not contains_marker(path, {"runtime.json"}):
            if not any((path / name).exists() or (path / name).is_symlink() for name in RUNTIME_DIRS):
                return None
            raise ValueError(f"No installer receipt found in {path}")
        receipt = json.loads((path / "runtime.json").read_text(encoding="utf-8"))
        if not isinstance(receipt, dict) or receipt.get("default") not in ("mlx", "llama.cpp"):
            raise ValueError(f"Invalid Mesh runtime receipt in {path}")
    return path


def state_files(states):
    locks, demos = set(), set()
    for state in states:
        for parent in state.parents:
            locks.update(path for name in LOCK_NAMES if (path := parent / name).is_file())
        for directory, _, filenames in os.walk(state):
            folder = Path(directory)
            locks.update(folder / name for name in LOCK_NAMES.intersection(filenames))
            locks.update(folder / name for name in filenames
                         if name.startswith(".mesh-worker-") and name.endswith(".lock"))
            if folder.name == "host-reservations":
                locks.update(folder / name for name in filenames if name.startswith("reservation-"))
            if "demo.json" in filenames and contains_marker(folder, {"demo.json"}):
                demos.add(folder)
    return sorted(locks), sorted(demos)


def registered_profiles(states):
    """Remove portal registrations that point to a profile the user selected."""
    if PORTAL.is_symlink():
        return set()
    registrations = set()
    for path in PORTAL.glob("joined-*/joined.json"):
        if path.is_symlink() or path.parent.is_symlink():
            continue
        try:
            profile = Path(json.loads(path.read_text(encoding="utf-8"))["profile"]).resolve()
        except (OSError, ValueError, KeyError, TypeError):
            continue
        if any(profile == state or state in profile.parents for state in states):
            registrations.add(path.parent)
    return registrations


def launcher_logs(states):
    if PORTAL.is_symlink():
        return []
    logs = []
    for log in PORTAL.glob("launcher-*.log"):
        if log.is_file() and not log.is_symlink():
            with log.open(encoding="utf-8", errors="replace") as stream:
                line = stream.readline()
                if line.startswith("State: ") and Path(line.removeprefix("State: ").rstrip("\r\n")).resolve() in states:
                    logs.append(log)
    return sorted(logs)


@contextmanager
def inactive(lock):
    if lock.is_symlink():
        raise ValueError(f"Refusing to follow a linked Mesh lock at {lock}")
    with lock.open("r+b") as stream:
        try:
            if os.name == "nt":
                import msvcrt
                msvcrt.locking(stream.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as err:
            if err.errno in (errno.EACCES, errno.EAGAIN, errno.EDEADLK):
                raise ValueError(f"Mesh is using {lock.parent}. Stop the portal, launcher, or worker and retry.") from err
            raise
        yield


def remove(path):
    if path.is_symlink() or not path.is_dir():
        path.unlink(missing_ok=True)
    else:
        shutil.rmtree(path)


def uninstall(args):
    if args.leave and (args.state or args.runtime_dir):
        raise ValueError("Use --leave by itself to remove one cluster profile.")
    requested = [args.leave] if args.leave else [DEVICE, ROOT / "mesh-device", *args.state]
    states = {path for item in requested if (path := state_directory(item)) is not None}
    runtime = None
    logs = []
    libraries = set()
    if args.leave:
        states.update(registered_profiles(states))
        logs = launcher_logs(states)
    else:
        states.update(path for item in (PORTAL, DEMO, ROOT / ".mesh-grafana-portal", ROOT / ".mesh-grafana-demo", cache_directory())
                      if item is not None and (path := existing_dir(item)) is not None)
        libraries.update(path for item in (DATA_ROOT / "models", ROOT / "models", ROOT / ".venv")
                         if (path := existing_dir(item)) is not None)
        configured = os.environ.get("MESH_RUNTIME_CONFIG")
        if configured and not args.runtime_dir and Path(configured).name != "runtime.json":
            raise ValueError("Pass --runtime-dir with the installer destination that contains runtime.json.")
        runtime = runtime_directory(args.runtime_dir or (Path(configured).parent if configured else RUNTIME))
        default_runtime = existing_dir(RUNTIME)
        if default_runtime:
            libraries.add(default_runtime)

    directories = states | libraries
    directories = sorted(path for path in directories if not any(parent in directories for parent in path.parents))
    runtime_items = []
    if runtime and not any(runtime == folder or folder in runtime.parents for folder in directories):
        runtime_items = [runtime / name for name in (*RUNTIME_DIRS, "runtime.json", "runtime.json.tmp")
                         if (runtime / name).exists() or (runtime / name).is_symlink()]
    locks, demos = state_files(states)
    paths = [*directories, *runtime_items, *logs]
    if not paths:
        print("No Mesh files found for this cleanup.")
        return
    print("Mesh cleanup will remove" if args.yes else "Mesh cleanup preview")
    for state in demos:
        print(f"  Docker containers, network, and observability volumes for {state}")
    for path in paths:
        print(f"  {path}")
    if not args.yes:
        print("Run again with --yes to apply this cleanup.")
        return
    with ExitStack() as active_checks:
        for path in locks:
            active_checks.enter_context(inactive(path))
        for state in demos:
            clean_observability(state)
        # Windows cannot delete an open lock file. The portal and workers must be stopped.
        if os.name == "nt":
            active_checks.close()
        for path in paths:
            remove(path)
        if runtime_items and not any(runtime.iterdir()):
            runtime.rmdir()
    print("Mesh cleanup complete.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--yes", action="store_true", help="apply the cleanup; preview by default")
    parser.add_argument("--leave", type=Path, metavar="STATE", help="remove only this local cluster profile")
    parser.add_argument("--state", type=Path, action="append", default=[], help="include an additional dedicated Mesh state directory")
    parser.add_argument("--runtime-dir", type=Path, help="include a custom installer destination")
    try:
        uninstall(parser.parse_args())
    except (OSError, ValueError) as err:
        parser.exit(1, f"{err}\n")


if __name__ == "__main__":
    main()
