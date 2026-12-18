"""Manage Mesh observability Compose projects."""

import argparse
import hashlib
import os
from pathlib import Path
import re
import secrets
import subprocess

from data_paths import data_root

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


def compose(state, config, *args, prometheus_config=None):
    env = dict(os.environ, COMPOSE_ANSI="never")
    env.update({f"MESH_{name.upper()}_PORT": str(port) for name, port in config["ports"].items()
                if name != "api"})
    env.update(MESH_DEMO_STATE=str(state), MESH_GRAFANA_PASSWORD=config["grafana_password"])
    if prometheus_config is not None:
        env["MESH_PROMETHEUS_CONFIG"] = str(prometheus_config)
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


def device_port(name, default):
    port = int(os.environ.get(name, default))
    if not 1 <= port <= 65535:
        raise ValueError(f"{name} must be a TCP port from 1 to 65535")
    return port


def device_observability(action):
    state = data_root() / "device-observability"
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    (state / "targets").mkdir(mode=0o700, exist_ok=True)
    password = state / "grafana-password"
    try:
        with os.fdopen(os.open(password, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as stream:
            stream.write(secrets.token_urlsafe(24))
    except FileExistsError:
        pass
    config = {
        "ports": {"grafana": device_port("MESH_GRAFANA_PORT", 3000), "otlp": device_port("MESH_OTLP_PORT", 4318)},
        "grafana_password": password.read_text(encoding="ascii"),
    }
    prometheus_config = state / "prometheus.yaml"
    port = device_port("MESH_PORTAL_METRICS_PORT", 9091)
    template = (HERE / "prometheus-mesh.yaml").read_text(encoding="utf-8")
    prometheus_config.write_text(template.replace("host.docker.internal:9091", f"host.docker.internal:{port}"), encoding="utf-8")
    args = ("up", "-d") if action == "up" else ("down",)
    output = compose(state, config, *args, prometheus_config=prometheus_config)
    if output:
        print(output)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="Manage the dashboard for the Go device portal")
    parser.add_argument("action", choices=("up", "down"))
    try:
        device_observability(parser.parse_args().action)
    except (OSError, ValueError, subprocess.CalledProcessError) as err:
        parser.exit(1, f"Could not configure portal observability: {err}\n")
