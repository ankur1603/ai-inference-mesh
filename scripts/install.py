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


def python_env(destination, requirements, needs_cmake=False):
    python = destination / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
    if not python.is_file():
        venv.EnvBuilder(with_pip=True).create(destination)
    run(python, "-m", "pip", "install", "-r", ROOT / "worker" / requirements)
    cmake = shutil.which("cmake")
    if needs_cmake and not cmake:
        run(python, "-m", "pip", "install", "cmake>=3.24,<5")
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


def install(args):
    selected = choose_runtime(args.runtime, platform.system(), platform.machine())
    if args.plan:
        print(json.dumps({"default": selected[0], "install": selected}))
        return
    root = args.destination.resolve()
    root.mkdir(parents=True, exist_ok=True)
    record = {"default": selected[0]}
    if "mlx" in selected:
        python, _ = python_env(root / "mlx", "requirements.txt")
        run(python, "-c", "import mlx.core, mlx_lm")
        record["mlx"] = {"backend": "mlx", "python": str(python), "script": str(ROOT / "worker/mlx_worker.py")}
    if "llama.cpp" in selected:
        python, cmake = python_env(root / "llama", "requirements-llama-stage.txt", needs_cmake=True)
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
    parser.add_argument("--plan", action="store_true", help="show runtime selection without installing")
    try:
        install(parser.parse_args())
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        parser.exit(1, f"{err}\n")


if __name__ == "__main__":
    main()
