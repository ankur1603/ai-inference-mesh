#!/usr/bin/env python3
"""Install the staged inference runtimes selected for this device."""

import argparse
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import venv

ROOT = Path(__file__).resolve().parents[1]
LLAMA_TAG = "v0.6.0"
LLAMA_COMMIT = "d81235049384534c167caea52b85a694f6103d14"
LLAMA_URL = "https://github.com/ggml-org/llama.cpp.git"


def choose_runtime(selection, system, machine):
    apple_silicon = system == "Darwin" and machine.lower() in ("arm64", "aarch64")
    if selection == "auto":
        return ("mlx",) if apple_silicon else ("llama.cpp",)
    if selection in ("mlx", "both") and not apple_silicon:
        raise ValueError("Mesh's MLX backend requires Apple Silicon. Select llama.cpp on this machine.")
    if selection == "both":
        return ("mlx", "llama.cpp")
    return (selection,)


def run(*args):
    subprocess.run([str(arg) for arg in args], cwd=ROOT, check=True)


def output(*args):
    return subprocess.check_output([str(arg) for arg in args], cwd=ROOT, text=True).strip()


def python_identity(python):
    return output(python, "-I", "-c",
                  "import platform, sys; print(sys.implementation.cache_tag, platform.machine().lower())")


def venv_python(destination):
    executable = Path("Scripts/python.exe" if os.name == "nt" else "bin/python")
    python = destination / executable
    if not python.is_file():
        return destination, python
    identity = python_identity(sys.executable)
    try:
        if python_identity(python) == identity:
            return destination, python
    except subprocess.CalledProcessError:
        pass
    # Keep the existing environment available while installing for the current interpreter.
    destination = destination.with_name(f"{destination.name}-{'-'.join(identity.split())}")
    python = destination / executable
    if python.is_file() and python_identity(python) != identity:
        raise ValueError(f"The environment at {destination} uses another interpreter. Choose a fresh --destination.")
    print(f"Using {destination} for the current Python interpreter.", flush=True)
    return destination, python


def python_env(destination, requirements, needs_cmake=False, *, index_url=None):
    destination, python = venv_python(destination)
    if not python.is_file():
        venv.EnvBuilder(with_pip=True).create(destination)
    index = ["--index-url", index_url] if index_url else []
    try:
        run(python, "-m", "pip", "install", *index, "-r", ROOT / "worker" / requirements)
    except subprocess.CalledProcessError:
        if requirements == "requirements.txt":
            raise ValueError(
                "MLX dependencies could not be installed for "
                f"{python_identity(python)} on macOS {platform.mac_ver()[0]}. "
                "If pip reports no matching distribution, check that your package index carries the pinned "
                "MLX wheels. Use --index-url https://pypi.org/simple if your network allows PyPI."
            ) from None
        raise
    cmake = shutil.which("cmake")
    if needs_cmake and not cmake:
        run(python, "-m", "pip", "install", *index, "cmake>=3.24,<5")
        cmake = python.with_name("cmake.exe" if os.name == "nt" else "cmake")
    return python, cmake


def build_llama(root, cmake, package_prefix, *, portable=False):
    build = root / "llama-build"
    artifacts = root / "native"
    artifacts.mkdir(exist_ok=True)
    source_path = ""
    prefix_path = ""
    if package_prefix:
        prefix_path = str(package_prefix.resolve())
    else:
        if not shutil.which("git"):
            raise ValueError("Install Git to build the pinned llama.cpp source, or pass --llama-prefix.")
        source = root / "llama-src"
        source.mkdir(exist_ok=True)
        if not (source / ".git").is_dir():
            run("git", "-C", source, "init", "--quiet")
        current = subprocess.run(
            ["git", "-C", str(source), "rev-parse", "--verify", "HEAD"],
            text=True, capture_output=True, check=False,
        ).stdout.strip()
        if current != LLAMA_COMMIT:
            run("git", "-C", source, "fetch", "--depth=1", LLAMA_URL, f"refs/tags/{LLAMA_TAG}")
            if output("git", "-C", source, "rev-parse", "FETCH_HEAD^{commit}") != LLAMA_COMMIT:
                raise ValueError("the llama.cpp tag did not resolve to the expected commit")
            run("git", "-C", source, "checkout", "--quiet", "--detach", LLAMA_COMMIT)
        source_path = str(source)
    run(cmake, "-S", ROOT / "worker/llama_stage", "-B", build,
        "-DCMAKE_BUILD_TYPE=Release", f"-DMESH_STAGE_OUTPUT={artifacts}",
        f"-DMESH_LLAMA_SOURCE={source_path}", f"-DCMAKE_PREFIX_PATH={prefix_path}",
        f"-DMESH_PORTABLE_STAGE={'ON' if portable else 'OFF'}")
    run(cmake, "--build", build, "--config", "Release", "--target", "mesh_llama_stage", "--parallel", "4")
    name = {"Windows": "mesh_llama_stage.dll", "Darwin": "libmesh_llama_stage.dylib"}.get(
        platform.system(), "libmesh_llama_stage.so")
    library = artifacts / name
    if not library.is_file():
        raise ValueError(f"stage library is missing after build: {library}")
    return library


def select_runtime(selection):
    system, machine = platform.system(), platform.machine().lower()
    if system == "Darwin" and machine == "x86_64" and selection != "llama.cpp":
        result = subprocess.run(["/usr/sbin/sysctl", "-in", "sysctl.proc_translated"], capture_output=True, text=True)
        if result.stdout.strip() == "1":
            raise ValueError("Python is running under Rosetta on an Apple Silicon Mac. "
                             "Run the installer with native arm64 Python 3.11 or 3.12.")
    selected = choose_runtime(selection, system, machine)
    if "mlx" in selected:
        mac_version = platform.mac_ver()[0]
        if mac_version and int(mac_version.split(".")[0]) < 14:
            raise ValueError(f"The pinned MLX wheel requires macOS 14 or newer. Detected macOS {mac_version}.")
        if sys.version_info < (3, 11):
            raise ValueError("Use native arm64 Python 3.11 or 3.12 to install the MLX worker.")
    return selected


def install(args):
    selected = select_runtime(args.runtime)
    if args.plan:
        print(json.dumps({"default": selected[0], "install": selected}))
        return
    root = args.destination.resolve()
    root.mkdir(parents=True, exist_ok=True)
    record = {"default": selected[0]}
    if "mlx" in selected:
        python, _ = python_env(root / "mlx", "requirements.txt", index_url=args.index_url)
        run(python, "-c", "import mlx.core, mlx_lm")
        record["mlx"] = {"backend": "mlx", "python": str(python), "script": str(ROOT / "worker/mlx_worker.py")}
    if "llama.cpp" in selected:
        python, cmake = python_env(root / "llama", "requirements-llama-stage.txt", needs_cmake=True, index_url=args.index_url)
        library = build_llama(root, cmake, args.llama_prefix)
        run(python, "-c", "import ctypes, gguf, numpy, sys; ctypes.CDLL(sys.argv[1]).mesh_stage_load", library)
        record["llama_cpp"] = {"backend": "llama.cpp", "python": str(python), "library": str(library),
                               "script": str(ROOT / "worker/llama_stage_worker.py")}
    receipt = root / "runtime.json"
    pending = root / "runtime.json.tmp"
    pending.write_text(json.dumps(record, indent=2) + "\n", encoding="utf-8")
    pending.replace(receipt)
    print(f"Installed {', '.join(selected)}. Mesh runtime configuration: {receipt}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runtime", choices=("auto", "mlx", "llama.cpp", "both"), default="auto")
    parser.add_argument("--destination", type=Path, default=ROOT / ".mesh-runtime")
    parser.add_argument("--llama-prefix", type=Path, help="use an existing compatible llama.cpp and ggml CMake installation")
    parser.add_argument("--index-url", help="override pip's configured package index")
    parser.add_argument("--plan", action="store_true", help="show runtime selection without installing")
    try:
        install(parser.parse_args())
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        parser.exit(1, f"{err}\n")


if __name__ == "__main__":
    main()
