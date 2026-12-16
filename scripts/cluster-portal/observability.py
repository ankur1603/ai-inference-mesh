"""Manage a single Mesh observability Compose project."""

import hashlib
import os
from pathlib import Path
import re
import subprocess

HERE = Path(__file__).resolve().parent


def compose_project(state, *, remember=False):
    marker = state / ".compose-project"
    try:
        project = marker.read_text(encoding="ascii").strip()
    except FileNotFoundError:
        # Saved clusters without a marker predate the new project name.
        prefix = "mlx-mesh" if (state / "demo.json").is_file() else "ai-inference-mesh"
        project = prefix + "-" + hashlib.sha256(os.fsencode(state)).hexdigest()[:10]
        if remember:
            with marker.open("x", encoding="ascii") as stream:
                stream.write(project + "\n")
        return project
    if not re.fullmatch(r"(?:ai-inference-mesh|mlx-mesh)-[0-9a-f]{10}", project):
        raise ValueError(f"Invalid observability project marker in {state}")
    return project


def compose(state, config, *args):
    env = dict(os.environ, COMPOSE_ANSI="never")
    env.update({f"MESH_{name.upper()}_PORT": str(port) for name, port in config["ports"].items()
                if name != "api"})
    env.update(MESH_DEMO_STATE=str(state), MESH_GRAFANA_PASSWORD=config["grafana_password"])
    project = compose_project(state, remember=args[:1] == ("up",))
    return subprocess.check_output(
        ["docker", "compose", "-p", project, "-f", str(HERE / "compose.yaml"), *args],
        cwd=HERE.parent.parent, env=env, text=True,
    ).strip()


def clean_observability(state):
    # Compose needs interpolation values even when tearing down a project.
    # These interpolation values are independent of the saved project identity.
    try:
        compose(state, {"ports": {"grafana": 3000, "otlp": 4318},
                        "grafana_password": "unused-for-cleanup"},
                "down", "--volumes", "--remove-orphans")
    except (OSError, subprocess.CalledProcessError) as err:
        raise ValueError(f"Docker could not clean up observability for {state}. Check Docker and retry.") from err
