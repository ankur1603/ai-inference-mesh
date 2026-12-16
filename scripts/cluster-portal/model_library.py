"""Discover prepared bundles and run the existing Safetensors partitioner."""

from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import subprocess
from urllib.parse import urlsplit

from worker.stage_architectures import stage_adapter_name


def read_object(path):
    contents = json.loads(path.read_text())
    if not isinstance(contents, dict):
        raise ValueError(f"Expected a JSON object in {path.name}.")
    return contents


@dataclass(frozen=True)
class Bundle:
    path: Path
    source: str
    stages: int
    architecture: str

    @classmethod
    def read(cls, path):
        if not path.is_absolute():
            raise ValueError("Choose an absolute path to a prepared bundle.")
        manifest = read_object(path / "bundle-manifest.json")
        stages = manifest.get("stage_count")
        if (manifest.get("format", "safetensors") != "safetensors" or type(stages) is not int
                or not 2 <= stages <= 256):
            raise ValueError("Expected a staged Safetensors bundle.")
        for rank in range(stages):
            stage = path / f"stage-{rank:03d}"
            if not all((stage / name).is_file() for name in (
                "config.json", "partition.json", "runtime.safetensors.index.json",
            )) or not any(stage.glob("model*.safetensors")):
                raise ValueError(f"Stage {rank} is incomplete.")
        config = read_object(path / "stage-000/config.json")
        stage_adapter_name(config)
        return cls(path, str(manifest.get("source") or path.name), stages, config["model_type"].capitalize())


def available_bundles(directory, default):
    paths = list(directory.iterdir()) if directory.is_dir() else []
    bundles = []
    seen = set()
    for path in sorted([default, *paths]):
        if path.name.startswith(".") or not path.is_dir():
            continue
        try:
            path = path.resolve()
            if path not in seen:
                bundles.append(Bundle.read(path))
                seen.add(path)
        except (OSError, ValueError):
            continue
    return bundles


def prepare_bundle(executable, directory, name, source, revision, stages, log):
    source = source.strip()
    path = Path(source).expanduser()
    if path.is_absolute():
        stage_adapter_name(read_object(path / "config.json"))
        source = str(path)
    else:
        url = urlsplit(source)
        if url.scheme == "https" and url.netloc == "huggingface.co":
            source = url.path.strip("/")
        if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", source):
            raise ValueError("Enter a Hugging Face model URL or a repository ID like mlx-community/Qwen3-0.6B-4bit.")
    suggested_name = path.name if path.is_absolute() else source.rsplit("/", 1)[-1]
    name = name.strip() or suggested_name
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,79}", name):
        raise ValueError("Use up to 80 letters, numbers, dots, hyphens, or underscores for the bundle name.")
    try:
        stages = int(stages or "3")
    except ValueError as err:
        raise ValueError("Choose a whole number of stages between 2 and 32.") from err
    if not 2 <= stages <= 32:
        raise ValueError("Choose between 2 and 32 stages.")
    if not os.access(executable, os.X_OK):
        raise ValueError("Install model-partitioner and start the portal with --partitioner pointing to model-partition.")
    output = directory / name
    if output.exists() or output.is_symlink():
        raise ValueError("A bundle with that name already exists.")
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    args = [str(executable), "create", "--format", "safetensors", "--source", source,
            "--output", str(output), "--partitions", str(stages)]
    if not path.is_absolute():
        args += ["--revision", revision.strip() or "main"]
    with log.open("w") as stream:
        process = subprocess.Popen(args, stdout=stream, stderr=subprocess.STDOUT, start_new_session=True)
    return output, process


def import_bundle(directory, source):
    path = Path(source.strip()).expanduser()
    if path.name == "bundle-manifest.json":
        path = path.parent
    bundle = Bundle.read(path.resolve() if path.is_absolute() else path)
    if bundle.path.name.startswith("."):
        raise ValueError("Use a bundle directory whose name does not start with a dot.")
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    entry = directory / bundle.path.name
    try:
        entry.symlink_to(bundle.path, target_is_directory=True)
    except FileExistsError:
        if entry.resolve() != bundle.path:
            raise ValueError("A different bundle in the library already uses this folder name.") from None
    return bundle
