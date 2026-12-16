#!/usr/bin/env python3
"""Open the local mesh setup portal or run the cluster from the CLI."""

import argparse
import base64
import contextlib
import fcntl
import hashlib
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import stat
import subprocess
import sys
from threading import Thread
import time
import urllib.error
import urllib.parse
import urllib.request

from observability import clean_observability, compose
from data_paths import data_root

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
# The portal shares checkpoint validation with the worker without loading MLX.
sys.path.append(str(REPO))
DEFAULT_BUNDLE = REPO.parent / "distributed-mlx-poc/models/qwen3-0.6b-3stage-v2"
DATA_ROOT = data_root()
DEFAULT_STATE = DATA_ROOT / "cluster"
PORTAL_ROOT = DATA_ROOT / "portal"
MODEL_LIBRARY = DATA_ROOT / "models"
PARTITIONER = REPO.parent / "model-partitioner/.venv/bin/model-partition"
SAMPLE = "Answer with only the city name. What is the capital of France?"
SCRAPE_HOST = "host.docker.internal"


def default_mlx_python():
    receipt = Path(os.environ.get("MESH_RUNTIME_CONFIG") or REPO / ".mesh-runtime/runtime.json")
    if receipt.is_file():
        runtime = json.loads(receipt.read_text(encoding="utf-8")).get("mlx")
        if runtime:
            return Path(runtime["python"])
    return REPO / ".venv/bin/python"


def run(*args, env=None):
    return subprocess.check_output([str(arg) for arg in args], cwd=REPO, env=env, text=True).strip()


def openssl(*args):
    result = subprocess.run(["openssl", *map(str, args)], capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError(result.stderr.strip())


def get(url, timeout=4, headers=None):
    with urllib.request.urlopen(urllib.request.Request(url, headers=headers or {}), timeout=timeout) as response:
        return response.read()


def wait_for(description, probe, timeout=45):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            result = probe()
            if result:
                return result
        except (OSError, ValueError) as err:
            last = err
        time.sleep(0.5)
    raise RuntimeError(f"{description} did not become ready" + (f" ({last})" if last else ""))


def free_ports(count):
    with contextlib.ExitStack() as stack:
        reservations = [stack.enter_context(socket.socket()) for _ in range(count)]
        for listener in reservations:
            listener.bind(("127.0.0.1", 0))
        return [listener.getsockname()[1] for listener in reservations]


def issue_certificate(state, name):
    tls = state / "tls"
    peer = tls / name
    peer.mkdir(exist_ok=True)
    key, cert = peer / "peer.key", peer / "peer.pem"
    csr = peer / "peer.csr"
    openssl("req", "-new", "-newkey", "rsa:2048", "-nodes", "-subj", f"/CN={name}",
        "-keyout", key, "-out", csr)
    openssl("x509", "-req", "-in", csr, "-CA", tls / "ca.pem", "-CAkey", tls / "ca.key",
        "-set_serial", hex(secrets.randbits(120)), "-days", 7, "-extfile", tls / "peer.ext", "-out", cert)
    return ["-peer-ca", tls / "ca.pem", "-peer-cert", cert, "-peer-key", key]


def stop_process(process):
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=12)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait()


def supervise(processes, tick=None):
    while True:
        check_processes(processes)
        if tick is not None:
            tick()
        time.sleep(1)


def check_processes(processes):
    for process, log in processes:
        if process.poll() is not None:
            raise RuntimeError(f"A mesh daemon exited. See {log}")


class ArtifactHandler(SimpleHTTPRequestHandler):
    def __init__(self, *args, allowed, **kwargs):
        self.allowed = allowed
        super().__init__(*args, **kwargs)

    def log_message(self, format, *args):
        pass

    def send_head(self):
        port = self.server.server_port
        if self.headers.get("Host") not in (f"127.0.0.1:{port}", f"localhost:{port}"):
            self.send_error(403)
            return None
        path = urllib.parse.unquote(self.path)
        entry = self.allowed.get(path)
        if entry is None:
            self.send_error(404)
            return None
        try:
            with contextlib.ExitStack() as stack:
                root, parts, expected = entry
                directory = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
                stack.callback(os.close, directory)
                for part in parts[:-1]:
                    directory = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory)
                    stack.callback(os.close, directory)
                fd = os.open(parts[-1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
                details = os.fstat(fd)
                if not stat.S_ISREG(details.st_mode) or details.st_size != expected:
                    os.close(fd)
                    raise OSError("invalid artifact file")
                body = os.fdopen(fd, "rb")
        except OSError:
            self.send_error(404)
            return None
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(details.st_size))
        self.end_headers()
        return body


def artifact_origin(state, bundle, stages):
    origin = state / "artifacts"
    origin.mkdir(exist_ok=True)
    manifest = origin / "bundle-manifest.json.tmp"
    with manifest.open("xb") as output:
        output.write((bundle / "bundle-manifest.json").read_bytes())
    manifest.replace(origin / "bundle-manifest.json")
    for name in (f"stage-{rank:03d}" for rank in range(stages)):
        link = origin / name
        if not link.is_symlink():
            link.symlink_to(bundle / name)
        elif link.resolve() != bundle / name:
            raise ValueError("saved artifact origin points to a different bundle")
    origin_command = state / "mesh"
    run(origin_command, "cluster", "index-bundle", "-dir", origin)
    index_path = origin / "mesh-artifacts.json"
    index = json.loads(index_path.read_text())
    allowed = {"/mesh-artifacts.json": (origin, ("mesh-artifacts.json",), index_path.stat().st_size),
               "/bundle-manifest.json": (bundle, ("bundle-manifest.json",), index["bundle"]["bytes"])}
    for rank, files in enumerate(index["stages"]):
        stage = f"stage-{rank:03d}"
        for item in files:
            name = item["name"]
            allowed[f"/{stage}/{name}"] = (bundle, (stage, name), item["bytes"])
    server = ThreadingHTTPServer(("127.0.0.1", 0), partial(ArtifactHandler, allowed=allowed))
    Thread(target=server.serve_forever, daemon=True).start()
    shared = index["bundle"]["bytes"] + index_path.stat().st_size
    mib = 1 << 20
    disk = [max(1, (shared + sum(f["bytes"] for f in files) + mib - 1) // mib) for files in index["stages"]]
    weights = [max(1, (sum(f["bytes"] for f in files
                          if f["name"].startswith("model") and f["name"].endswith(".safetensors")) + mib - 1) // mib)
               for files in index["stages"]]
    return server, disk, weights


class Demo:
    def __init__(self, state, config):
        self.state = state
        self.config = config
        self.binary = state / "mesh"
        self.processes = []

    def cluster(self, *args):
        return run(self.binary, "cluster", *args)

    def compose(self, *args):
        return compose(self.state, self.config, *args)

    def spawn(self, name, *flags):
        log = self.state / (name + ".log")
        env = dict(os.environ, OTEL_SERVICE_NAME="mesh-" + name, OTEL_BSP_SCHEDULE_DELAY="300",
                   MESH_GRAFANA_URL=self.url("grafana"), MESH_OTLP_URL=self.url("otlp"),
                   OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=self.url("otlp") + "/v1/traces")
        if name == "requester":
            env["MESH_LOCAL_STAGE_PLANNING"] = "1"
        args = [self.binary, "-python", self.config["python"], "-metrics-listen", "127.0.0.1:0",
                "-metrics-host", SCRAPE_HOST, *issue_certificate(self.state, name), *flags]
        with log.open("w") as output:
            process = subprocess.Popen([str(arg) for arg in args], cwd=REPO, env=env,
                                       stdout=output, stderr=subprocess.STDOUT, start_new_session=True)
        self.processes.append((process, log))
        return process, log

    def read_log(self, daemon, pattern):
        process, log = daemon

        def scan():
            content = log.read_text()
            if process.poll() is not None:
                raise RuntimeError(f"{log.name} exited. Last lines:\n" + "\n".join(content.splitlines()[-8:]))
            return re.search(pattern, content, re.MULTILINE)

        return wait_for(f"{log.name} ({pattern})", scan).group(1)

    def target(self, name, role, daemon):
        port = self.read_log(daemon, r"metrics at http://127\.0\.0\.1:(\d+)/metrics")
        path = self.state / "targets" / (name + ".json")
        temp = path.with_suffix(".tmp")
        temp.write_text(json.dumps([{"targets": [f"{SCRAPE_HOST}:{port}"], "labels": {"node": name, "role": role}}]))
        temp.chmod(0o644)
        temp.replace(path)
        return path, port

    def stage(self, rank, name, seed=None, node_name="", wait_ready=True, model=None, budget=None):
        work = self.state / name
        self.cluster("join", "-dir", work, "-descriptor", self.state / "author/cluster.json",
                     "-cluster-id", self.config["cluster_id"], "-node-name", node_name)
        disk, weights = budget or (self.config["disk_mib"][rank], self.config["weight_mib"][rank])
        cache = work / "artifacts"
        if model and model != self.config["model"]:
            cache = work / "models" / hashlib.sha256(model.encode()).hexdigest()
        flags = ["-cluster-state", work, "-model-id", model or self.config["model"], "-artifact-cache", cache,
                 "-worker-host", "Local Mac",
                 "-worker-disk-mib", disk, "-worker-weights-mib", weights,
                 "-stage-index", rank, "-peer-listen", "127.0.0.1:0"]
        if seed:
            flags += ["-discovery-seeds", seed]
        daemon = self.spawn(name, *flags)
        address = self.read_log(daemon, r"discovery address (/ip4/127\.0\.0\.1/tcp/\d+/p2p/\w+)")
        if wait_ready:
            self.read_log(daemon, r"on QUIC (127\.0\.0\.1:\d+)")
        target, _ = self.target(name, "worker", daemon)
        return address, target

    def start_stages(self, model, budgets):
        for rank, budget in budgets.items():
            self.stage(rank, f"stage-{rank:03d}", self.config["seed"], wait_ready=False,
                       model=model, budget=budget)
            print(f"Joined stage {rank} for {model}", flush=True)

    def stop_stages(self, requester):
        for daemon in reversed(self.processes):
            if daemon != requester:
                process, log = daemon
                stop_process(process)
                (self.state / "targets" / log.with_suffix(".json").name).unlink(missing_ok=True)
        self.processes[:] = [requester]

    def route_ready(self, model):
        check_processes(self.processes)
        page = 1
        while True:
            report = json.loads(get(self.url("api") + f"/catalog/status?format=json&page={page}", timeout=15))
            for entry in report["models"]:
                if entry["model"] == model:
                    return entry["state"] in ("Ready", "Ready with backup")
            if page >= report["pages"]:
                return False
            page += 1

    def stage_budgets(self, model):
        rows = json.loads(self.cluster("stage-budgets", "-dir", self.state / "author", "-model-id", model))
        memory = int(run("sysctl", "-n", "hw.memsize"))
        if sum(row["weight_bytes"] for row in rows) > memory // 2:
            raise ValueError("Model weights exceed half of this Mac's physical memory.")
        mib = 1 << 20
        return {row["rank"]: ((row["disk_bytes"] + mib - 1) // mib,
                              (row["weight_bytes"] + mib - 1) // mib) for row in rows}

    def worker_control(self, requester, initial_model, initial_budgets):
        from setup_portal import read_json

        selection = self.state / "local-model.json"
        active, budgets = initial_model, initial_budgets
        previous = None

        def publish(phase, error=""):
            write_json(self.state / "local-workers.json",
                       dict(model=active, phase=phase, error=error, request=previous))

        def apply():
            nonlocal active, budgets, previous
            request = read_json(selection)
            if not isinstance(request, dict) or request == previous:
                return
            previous = request
            desired = request["model"]
            if desired == active:
                publish("Serving" if active else "Offloaded")
                return
            old_model, old_budgets = active, budgets
            stopped = False
            try:
                publish("Preparing")
                next_budgets = self.stage_budgets(desired) if desired else {}
                stopped = True
                self.stop_stages(requester)
                active, budgets = desired, next_budgets
                if active:
                    publish("Loading")
                    self.start_stages(active, budgets)
                    wait_for(f"a complete route for {active}", lambda: self.route_ready(active), 180)
                publish("Serving" if active else "Offloaded")
            except (OSError, ValueError, RuntimeError, subprocess.CalledProcessError) as error:
                print(f"Could not switch local workers: {error}", flush=True)
                if stopped:
                    self.stop_stages(requester)
                    active, budgets = old_model, old_budgets
                    self.start_stages(active, budgets)
                publish("Switch failed", "See the startup log for details. You can retry or select another model.")

        publish("Serving" if active else "Offloaded")
        return apply

    def url(self, name):
        return f"http://127.0.0.1:{self.config['ports'][name]}"

    def metrics_query(self, query):
        path = "/api/v1/query?" + urllib.parse.urlencode({"query": query})
        return json.loads(self.backend("prometheus", path))["data"]["result"]

    def backend(self, name, path):
        password = self.config["grafana_password"]
        auth = base64.b64encode(f"admin:{password}".encode()).decode()
        return get(self.url("grafana") + f"/api/datasources/proxy/uid/mesh-{name}" + path,
                   headers={"Authorization": "Basic " + auth})

    def locate_trace(self, trace_id):
        wait_for("Tempo trace", lambda: json.loads(self.backend("tempo", "/api/traces/" + trace_id)))
        pane = {"datasource": "mesh-tempo", "queries": [{"refId": "A",
                 "datasource": {"type": "tempo", "uid": "mesh-tempo"}, "queryType": "traceql", "query": trace_id}],
                "range": {"from": "now-1h", "to": "now"}}
        return self.url("grafana") + "/explore?" + urllib.parse.urlencode({
            "schemaVersion": 1, "orgId": 1, "panes": json.dumps({"trace": pane}, separators=(",", ":")),
        })

    def request(self, prompt):
        body = json.dumps({"model": self.config["model"], "stream": True, "max_completion_tokens": 128,
                           "messages": [{"role": "user", "content": prompt}]}).encode()
        request = urllib.request.Request(self.url("api") + "/v1/chat/completions", body,
                                         {"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                request_id, trace_id = (response.headers[key] for key in ("X-Request-ID", "X-Trace-ID"))
                complete = False
                for line in response:
                    if not line.startswith(b"data: "):
                        continue
                    event = line[6:].strip()
                    if event == b"[DONE]":
                        complete = True
                        break
                    data = json.loads(event)
                    if "error" in data:
                        raise RuntimeError(data["error"]["message"])
                    for choice in data["choices"]:
                        print(choice["delta"].get("content", ""), end="", flush=True)
                if not complete:
                    raise RuntimeError("The requester closed the stream before completion")
        except urllib.error.HTTPError as err:
            raise RuntimeError(err.read().decode()) from err
        print(f"\nRequest ID: {request_id}", flush=True)
        if trace_id:
            print(f"Trace ID: {trace_id}", flush=True)
            print("Open the trace:", self.locate_trace(trace_id), flush=True)

    def close(self):
        for process, _ in reversed(self.processes):
            stop_process(process)


def run_cluster(args):
    bundle_config = None
    existing = False
    if args.action == "up":
        bundle_config = validate_bundle(args)
        # Check Docker before allocating state for a new cluster.
        run("docker", "info", "--format", "{{.ServerVersion}}")
        args.state.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        existing = args.state.exists()
        if not existing:
            args.state.mkdir(mode=0o700)
        elif args.state.is_symlink() or not (args.state / "draft.json").is_file():
            raise ValueError("This state directory already exists. Choose a new path or resume the saved cluster.")
    elif args.action == "resume" and not (args.state / ".launcher.lock").exists():
        from setup_portal import launcher_active

        if launcher_active(args.state):
            raise ValueError("This cluster already has a running launcher.")
    with (args.state / ".launcher.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as err:
            raise ValueError("This cluster already has a running launcher.") from err
        if existing:
            saved = json.loads((args.state / "draft.json").read_text())
            expected = {"name": args.name, "bundle": str(bundle_config[0]), "python": str(bundle_config[1]), "model": args.model}
            if (args.state / "demo.json").exists() or any(saved.get(key) != value for key, value in expected.items()):
                raise ValueError("Start this cluster using its saved setup or resume it from the cluster list.")
        if args.action == "connect":
            start_joined(args.state)
        else:
            start(args, bundle_config)


def start_joined(state):
    settings = json.loads((state / "joined.json").read_text())
    binary = state / "mesh"
    run("go", "build", "-o", binary, "./cmd/mesh")
    args = [binary, "-cluster-state", settings["profile"], "-listen", "127.0.0.1:0",
            "-discovery-key", state / "requester.identity",
            "-peer-ca", settings["ca"], "-peer-cert", settings["cert"], "-peer-key", settings["key"],
            "-discovery-seeds", settings["seeds"]]
    log = state / "requester.log"
    with log.open("w") as stream:
        process = subprocess.Popen(list(map(str, args)), cwd=REPO, stdout=stream, stderr=subprocess.STDOUT,
                                   start_new_session=True)
    try:
        def listener():
            if process.poll() is not None:
                raise RuntimeError(f"The joined requester stopped. See {log}")
            return re.search(r"at (http://127\.0\.0\.1:\d+)/v1", log.read_text())

        base = wait_for("joined requester", listener).group(1)
        write_ready(state, dict(name=settings["name"], api=base + "/v1", status=base + "/catalog/status"))
        supervise([(process, log)])
    finally:
        stop_process(process)


def write_json(path, info):
    marker = path.with_suffix(".tmp")
    marker.write_text(json.dumps(info))
    marker.replace(path)


def write_ready(state, info):
    write_json(state / "ready.json", info)


def validate_bundle(args):
    bundle = args.bundle.resolve()
    python = args.python.absolute()
    stages = json.loads((bundle / "bundle-manifest.json").read_text())["stage_count"]
    ranks = list(range(stages)) if args.ranks is None else [int(rank) for rank in args.ranks.split(",")]
    if not ranks or len(ranks) != len(set(ranks)) or not all(0 <= rank < stages for rank in ranks):
        raise ValueError(f"choose distinct ranks in 0..{stages-1}")
    if not python.is_file():
        raise ValueError(f"MLX Python executable not found at {python}")
    return bundle, python, stages, ranks


def start(args, bundle_config=None):
    resumed = args.action == "resume"
    saved = json.loads((args.state / "demo.json").read_text()) if resumed else {}
    if resumed:
        descriptor = json.loads((args.state / "author/cluster.json").read_text())["cluster"]
        args.bundle, args.python = Path(saved["bundle"]), Path(saved["python"])
        args.name, args.model = descriptor["name"], saved["model"]
        ranks = saved.get("ranks")
        args.ranks = ",".join(map(str, ranks)) if ranks else None
        args.api_port, args.grafana_port, args.no_sample = 0, 0, True
    bundle, python, stages, ranks = bundle_config or validate_bundle(args)
    if resumed:
        run("docker", "info", "--format", "{{.ServerVersion}}")
    (args.state / "tls").mkdir(exist_ok=True)
    (args.state / "targets").mkdir(exist_ok=True)
    (args.state / "targets").chmod(0o755)
    names = ("api", "grafana", "prometheus", "tempo", "otlp")
    ports = dict(zip(names, free_ports(len(names))))
    for name in ("api", "grafana"):
        override = getattr(args, name + "_port")
        if override:
            ports[name] = override
    if len(set(ports.values())) != len(ports):
        raise ValueError("API and observability port assignments must be distinct")
    demo = Demo(args.state, dict(bundle=str(bundle), python=str(python), model=args.model,
                                 ports=ports, stages=stages, ranks=ranks,
                                 grafana_password=saved.get("grafana_password") or secrets.token_urlsafe(24)))
    tls = args.state / "tls"
    author = args.state / "author"
    existing = (author / "cluster.json").is_file()
    ca_valid = existing and (tls / "ca.key").is_file() and subprocess.run(
        ["openssl", "x509", "-checkend", "0", "-noout", "-in", str(tls / "ca.pem")], capture_output=True,
    ).returncode == 0
    if not ca_valid:
        openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "7",
            "-subj", "/CN=AI Inference Mesh local CA", "-keyout", tls / "ca.key", "-out", tls / "ca.pem")
    (tls / "peer.ext").write_text("subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth,clientAuth\n")
    run("go", "build", "-o", demo.binary, "./cmd/mesh")
    cluster_id = (json.loads((author / "cluster.json").read_text())["cluster"]["id"] if existing
                  else demo.cluster("create", "-dir", author, "-name", args.name))
    demo.config["cluster_id"] = cluster_id
    origin, disk, weights = artifact_origin(args.state, bundle, stages)
    demo.config.update(disk_mib=disk, weight_mib=weights)
    try:
        source = f"http://127.0.0.1:{origin.server_port}/mesh-artifacts.json"
        previous_origins = os.environ.get("MESH_ARTIFACT_ORIGINS", "")
        os.environ["MESH_ARTIFACT_ORIGINS"] = ",".join(filter(None, (previous_origins, source.rsplit("/", 1)[0])))
        catalog = json.loads((author / "catalog.json").read_text())["catalog"]
        digest = hashlib.sha256((bundle / "bundle-manifest.json").read_bytes()).hexdigest()
        managed_model = next((model for model in catalog["models"] if
                              model["alias"] == args.model and model["bundle_sha256"] == digest), None)
        old_source = managed_model.get("artifact_url", "") if managed_model else ""
        managed = not resumed or bool(old_source and (old_source == saved.get("artifact_source") or (
            "artifact_source" not in saved and re.fullmatch(r"http://127\.0\.0\.1:\d+/mesh-artifacts\.json", old_source)
        )))
        if managed:
            demo.cluster("add-model", "-dir", author, "-model-id", args.model, "-artifact-url", source)
            demo.config["artifact_source"] = source
        print("Starting Grafana, Prometheus, and Tempo", flush=True)
        print(demo.compose("up", "-d"), end="")
        wait_for("Grafana", lambda: get(demo.url("grafana") + "/api/health"), 90)
        wait_for("Tempo", lambda: demo.backend("tempo", "/ready"), 90)
        requester = demo.spawn("requester", "-cluster-state", author, "-catalog-admin", "-host-metrics",
                               "-listen", f"127.0.0.1:{ports['api']}")
        _, requester_metrics_port = demo.target("requester", "requester", requester)
        demo.config["seed"] = demo.read_log(requester, r"discovery address (/ip4/127\.0\.0\.1/tcp/\d+/p2p/\w+)")
        initial = not (args.state / "local-model.json").exists()
        initial_budgets = {rank: (disk[rank], weights[rank]) for rank in ranks} if initial else {}
        if initial:
            demo.start_stages(args.model, initial_budgets)
        tick = demo.worker_control(requester, args.model if initial else "", initial_budgets)
        write_json(args.state / "demo.json", demo.config)
        expected = {"requester", *(f"stage-{rank:03d}" for rank in initial_budgets)}
        wait_for("Prometheus to scrape every demo daemon", lambda: expected.issubset(
            target["metric"].get("node") for target in demo.metrics_query('up{job="mlx-mesh"} == 1')), 40)
        print("Cluster ID:", cluster_id, flush=True)
        print("OpenAI API base:", demo.url("api") + "/v1", flush=True)
        print("Catalog and chat:", demo.url("api") + "/catalog", flush=True)
        print("Cluster status:", demo.url("api") + "/catalog/status", flush=True)
        print("Grafana dashboard:", demo.url("grafana") + "/d/mlx-mesh/mlx-mesh", flush=True)
        print("OTLP trace receiver:", demo.url("otlp") + "/v1/traces", flush=True)
        print("State:", args.state, flush=True)
        if initial and len(ranks) == stages and managed:
            wait_for(f"a complete route for {args.model}", lambda: demo.route_ready(args.model))
            if not args.no_sample:
                demo.request(SAMPLE)
        write_ready(args.state, {
            "name": args.name, "api": demo.url("api") + "/v1", "catalog": demo.url("api") + "/catalog",
            "status": demo.url("api") + "/catalog/status", "grafana": demo.url("grafana") + "/d/mlx-mesh/mlx-mesh",
            "metrics": f"http://127.0.0.1:{requester_metrics_port}/metrics",
            "otlp": demo.url("otlp") + "/v1/traces",
        })
        print("Keep this launcher running. Press Ctrl-C to stop.", flush=True)
        supervise(demo.processes, tick)
    finally:
        demo.close()
        origin.shutdown()
        origin.server_close()
        demo.compose("down")



def port_number(value):
    port = int(value)
    if not 0 <= port <= 65535:
        raise argparse.ArgumentTypeError("port must be in 0..65535")
    return port


def main():
    if sys.version_info < (3, 11):
        raise SystemExit(f"The cluster launcher requires Python 3.11 or newer. Found {sys.version.split()[0]}. "
                         "On Apple Silicon, run bash scripts/setup-macos.sh --start.")
    os.umask(0o077)
    default_python = default_mlx_python()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--state", type=Path, help="cluster state directory (the portal can allocate a new path)")
    commands = parser.add_subparsers(dest="action")
    portal = commands.add_parser("portal", help="open the setup portal (default)")
    listener = portal.add_mutually_exclusive_group()
    listener.add_argument("--port", type=port_number, help="standalone development listener")
    listener.add_argument("--socket", type=Path, help=argparse.SUPPRESS)
    portal.add_argument("--bundle", type=Path, default=DEFAULT_BUNDLE)
    portal.add_argument("--python", type=Path, default=default_python)
    portal.add_argument("--library", type=Path, default=MODEL_LIBRARY)
    portal.add_argument("--partitioner", type=Path, default=PARTITIONER)
    portal.add_argument("--joined-state", type=Path, help="register a previously joined cluster profile")
    portal.add_argument("--register-only", action="store_true", help="store the joined profile and exit")
    portal.add_argument("--peer-ca", type=Path)
    portal.add_argument("--peer-cert", type=Path)
    portal.add_argument("--peer-key", type=Path)
    portal.add_argument("--discovery-seeds", default="")
    up = commands.add_parser("up")
    up.add_argument("--bundle", type=Path, default=DEFAULT_BUNDLE)
    up.add_argument("--python", type=Path, default=default_python)
    up.add_argument("--name", default="Local Mesh Cluster")
    up.add_argument("--model", default="qwen3")
    up.add_argument("--api-port", type=port_number, metavar="PORT", default=8085)
    up.add_argument("--grafana-port", type=port_number, metavar="PORT", default=3000)
    up.add_argument("--ranks", help="comma-separated initial stage ranks (default: all)")
    up.add_argument("--no-sample", action="store_true")
    commands.add_parser("resume", help="restart a saved local cluster using --state")
    commands.add_parser("connect", help="open a requester for a registered joined profile")
    commands.add_parser("request").add_argument("prompt")
    add = commands.add_parser("add-node")
    add.add_argument("rank", type=int)
    add.add_argument("--name", default="", help="display name in the cluster (defaults to login name)")
    args = parser.parse_args()
    try:
        if args.action in (None, "portal"):
            from setup_portal import register_joined, serve_portal

            if not os.environ.get("MESH_DATA_DIR") and not PORTAL_ROOT.exists() and (REPO / ".mesh-grafana-portal").is_dir():
                raise ValueError("Existing portal state found in .mesh-grafana-portal. Move it to the portal folder in the data directory before starting.")
            socket_path = getattr(args, "socket", None)
            port = getattr(args, "port", None)
            if getattr(args, "register_only", False):
                if not args.joined_state:
                    raise ValueError("--register-only requires --joined-state.")
                register_joined(PORTAL_ROOT, args.joined_state, args.peer_ca, args.peer_cert, args.peer_key,
                                args.discovery_seeds)
                return
            if socket_path is None and port is None:
                raise ValueError("Start the Mesh portal with bash scripts/start-portal.sh.")
            PORTAL_ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
            with (PORTAL_ROOT / ".setup.lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                if getattr(args, "joined_state", None):
                    register_joined(PORTAL_ROOT, args.joined_state, args.peer_ca, args.peer_cert, args.peer_key,
                                    args.discovery_seeds)
                serve_portal(port, Path(__file__).resolve(), PORTAL_ROOT,
                             args.state.absolute() if args.state else None,
                             getattr(args, "bundle", DEFAULT_BUNDLE).absolute(),
                             getattr(args, "python", default_python).absolute(),
                             getattr(args, "library", MODEL_LIBRARY).absolute(),
                             getattr(args, "partitioner", PARTITIONER).absolute(), clean_observability,
                             socket_path=socket_path)
            return
        args.state = (args.state or DEFAULT_STATE).absolute()
        if args.action in ("up", "resume", "connect"):
            run_cluster(args)
            return
        demo = Demo(args.state, json.loads((args.state / "demo.json").read_text()))
        if args.action == "request":
            demo.request(args.prompt)
            return
        if not 0 <= args.rank < demo.config["stages"]:
            raise ValueError("stage rank outside the approved bundle")
        name = f"stage-{args.rank:03d}-{secrets.token_hex(3)}"
        with (args.state / f".mesh-worker-{name}.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            target = None
            try:
                _, target = demo.stage(args.rank, name, demo.config["seed"], args.name)
                print(f"Joined {name}. Keep this process running to serve the stage.", flush=True)
                supervise(demo.processes)
            finally:
                demo.close()
                if target:
                    target.unlink(missing_ok=True)
    except KeyboardInterrupt:
        print("Stopped.", file=sys.stderr)
    except (OSError, ValueError, RuntimeError, subprocess.CalledProcessError) as err:
        parser.exit(1, f"{err}\n")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: signal.raise_signal(signal.SIGINT))
    main()
