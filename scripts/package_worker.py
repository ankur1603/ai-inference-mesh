#!/usr/bin/env python3
"""Build a relocatable worker package on its target OS and architecture."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
from tempfile import TemporaryDirectory
from zipfile import ZIP_DEFLATED, ZipFile

from copy_worker import WORKER_DIR, copy_worker
from install import ROOT, build_llama


TARGETS = {
    ("Darwin", "arm64"): ("darwin-arm64", "mlx"),
    ("Windows", "amd64"): ("windows-amd64", "llama.cpp"),
}


def output(*args, env=None):
    return subprocess.check_output([str(arg) for arg in args], cwd=ROOT, env=env, text=True).strip()


def run(*args, env=None):
    subprocess.run([str(arg) for arg in args], cwd=ROOT, env=env, check=True)


def python_executable(root, windows):
    return root / ("python.exe" if windows else "bin/python3")


def stage_python(root, workspace, args, windows):
    if args.python_root:
        source = args.python_root.resolve(strict=True)
    else:
        installed = workspace / "managed-python"
        uv_env = dict(os.environ, UV_PYTHON_INSTALL_DIR=str(installed))
        run("uv", "python", "install", "--no-bin", "--no-registry", args.python, env=uv_env)
        interpreter = Path(output("uv", "python", "find", "--managed-python", "--no-project", args.python, env=uv_env))
        interpreter = (ROOT / interpreter).resolve(strict=True)
        source = interpreter.parent if windows else interpreter.parent.parent
        if not source.is_relative_to(installed.resolve()):
            raise ValueError(f"Portable Python was found outside the package build directory: {source}")
    # Materialize internal links so Windows Expand-Archive and ZIP tools do not need symlink support.
    for item in source.rglob("*"):
        if item.is_symlink() and not item.resolve().is_relative_to(source):
            raise ValueError(f"Portable Python contains an external link: {item}")
    shutil.copytree(source, root)
    python = python_executable(root, windows)
    if not python.is_file():
        raise ValueError("The portable Python directory does not contain its interpreter.")
    version = output(python, "-I", "-c", "import platform; print(platform.python_version())")
    if not version.startswith(("3.11.", "3.12.")):
        raise ValueError("Worker packaging requires portable Python 3.11 or 3.12.")
    return python


def prepare_runtime(package, workspace, args, backend, windows):
    python = stage_python(package / "python", workspace, args, windows)
    requirements = "requirements.txt" if backend == "mlx" else "requirements-llama-stage.txt"
    site_packages = Path(output(python, "-I", "-c", "import sysconfig; print(sysconfig.get_path('purelib'))")).resolve()
    if not site_packages.is_relative_to(package / "python"):
        raise ValueError("Portable Python would install packages outside the worker package.")
    run("uv", "pip", "install", "--python", python, "--target", site_packages, "--only-binary", ":all:", "--link-mode", "copy",
        "-r", WORKER_DIR / requirements)
    worker = package / "worker"
    copy_worker(worker)
    config = {"backend": backend, "python": python.relative_to(package).as_posix()}
    if backend == "mlx":
        key, script = "mlx", "mlx_worker.py"
    else:
        key, script = "llama_cpp", "llama_stage_worker.py"
        build_root = workspace / "llama-build-inputs"
        build_root.mkdir()
        library = build_llama(build_root, shutil.which("cmake"), None, portable=True)
        destination = package / "native" / library.name
        destination.parent.mkdir()
        shutil.copy2(library, destination)
        shutil.copy2(build_root / "llama-src" / "LICENSE", destination.parent / "llama.cpp-LICENSE.txt")
        config["library"] = destination.relative_to(package).as_posix()
    config["script"] = (worker / script).relative_to(package).as_posix()
    (package / "mesh-runtime.json").write_text(json.dumps({"default": backend, key: config}, indent=2) + "\n")
    return config


def verify_runtime(package, config):
    python = package / config["python"]
    if config["backend"] == "mlx":
        run(python, "-I", "-c", "import mlx.core, mlx_lm")
    else:
        run(python, "-I", "-c", "import ctypes, gguf, numpy, sys; ctypes.CDLL(sys.argv[1]).mesh_stage_load",
            package / config["library"])
        run(python, "-I", "-c",
            "from transformers.utils.chat_template_utils import render_jinja_template; "
            "text, _ = render_jinja_template(conversations=[[{'role':'user','content':'ok'}]], "
            "chat_template='{{ messages[0].content }}'); "
            "raise SystemExit(text != ['ok'])")
        script = package / config["script"]
        if output(python, script, "--probe-endpoints", package / config["library"]) != "native_endpoints_v1":
            raise ValueError("Missing native stage endpoint support.")
        if output(python, script, "--probe-q8") != "native_q8_v1":
            raise ValueError("Missing Q8 stage conversion support.")
    run(python, package / config["script"], "--help")


def build(args):
    machine = platform.machine().lower()
    system = platform.system()
    target = TARGETS.get((system, "amd64" if machine == "x86_64" else machine))
    if target is None:
        raise ValueError("Worker packaging currently targets Apple Silicon and x64 Windows.")
    platform_id, backend = target
    windows = platform_id.startswith("windows-")
    tools = ["go", "uv"] + (["git", "cmake"] if windows else [])
    missing = [tool for tool in tools if not shutil.which(tool)]
    if missing:
        raise ValueError(f"Install build tools first: {', '.join(missing)}.")
    output_dir = args.output_dir.resolve()
    output_dir.mkdir(parents=True, exist_ok=True)
    name = f"ai-inference-mesh-{args.version}-{platform_id}"
    archive = output_dir / (name + ".zip")
    if archive.exists():
        raise ValueError(f"Package already exists: {archive}")
    with TemporaryDirectory(prefix="mesh-package-", dir=output_dir) as tmp:
        workspace = Path(tmp).resolve()
        package = workspace / name
        package.mkdir()
        config = prepare_runtime(package, workspace, args, backend, windows)
        executable = "mesh.exe" if windows else "mesh"
        if windows:
            launcher = (ROOT / "scripts/Open Mesh.cmd").read_text(encoding="ascii")
            (package / "Open Mesh.cmd").write_text(launcher, encoding="ascii", newline="\r\n")
        goos, goarch = platform_id.split("-")
        subprocess.run(["go", "build", "-trimpath", "-ldflags", f"-X main.version={args.version}",
                        "-o", str(package / executable), "./cmd/mesh"], cwd=ROOT, check=True,
                       env=dict(os.environ, GOOS=goos, GOARCH=goarch))
        moved = workspace / "relocated" / name
        moved.parent.mkdir()
        package.rename(moved)
        verify_runtime(moved, config)
        if output(moved / executable, "version") != args.version:
            raise ValueError("Packaged binary reported the wrong version.")
        if args.wireguard_companion:
            companion = moved / ("mesh-vpn.exe" if windows else "mesh-vpn")
            shutil.copy2(args.wireguard_companion.resolve(strict=True), companion)
            run(companion, "service", "status", "-name", "packaging")
        pending = workspace / archive.name
        with ZipFile(pending, "w", ZIP_DEFLATED, compresslevel=5) as zipfile:
            for path in sorted(moved.rglob("*")):
                if path.is_file() and "__pycache__" not in path.parts:
                    zipfile.write(path, path.relative_to(moved.parent))
        with pending.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        # Do not overwrite an existing immutable release on a concurrent build.
        archive.hardlink_to(pending)
    archive.with_suffix(".zip.sha256").write_text(f"{digest}  {archive.name}\n", encoding="ascii")
    print(archive)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="release version such as 0.1.0-preview.1")
    parser.add_argument("--output-dir", type=Path, required=True)
    parser.add_argument("--python", default="3.11.15", help="uv-managed CPython version to bundle")
    parser.add_argument("--python-root", type=Path, help="use an existing portable CPython installation")
    parser.add_argument("--wireguard-companion", type=Path, help="bundle the locally built Mesh WireGuard companion for this target")
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9]+(?:[.-][A-Za-z0-9]+)*)?", args.version):
        parser.error("Enter a version such as 0.1.0-preview.1.")
    try:
        build(args)
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        parser.exit(1, f"{err}\n")


if __name__ == "__main__":
    main()
