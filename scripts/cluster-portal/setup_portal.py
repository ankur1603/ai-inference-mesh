"""Loopback web portal for explicitly starting a local demo cluster."""

from dataclasses import dataclass
from html import escape
from http.server import BaseHTTPRequestHandler, HTTPStatus, ThreadingHTTPServer
from ipaddress import ip_address
import fcntl
import json
import os
from pathlib import Path
import re
import secrets
import base64
import shutil
import stat
from socketserver import ThreadingUnixStreamServer
import subprocess
import sys
from threading import Lock
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import urlopen

from model_library import Bundle, available_bundles, import_bundle, prepare_bundle
from model_views import ADD_PATHS, add_view, library_view
from portal_ui import STYLESHEET, THEME_SCRIPT, action, hidden, link, page_shell


def read_json(path):
    try:
        return json.loads(path.read_text())
    except (OSError, ValueError):
        return None


def launcher_active(state):
    lock = state / ".launcher.lock"
    if lock.exists():
        with lock.open() as stream:
            try:
                fcntl.flock(stream, fcntl.LOCK_SH | fcntl.LOCK_NB)
            except BlockingIOError:
                return True
        return False
    # Earlier launchers did not hold a lock. Check their saved loopback listener.
    ready = read_json(state / "ready.json")
    if ready and re.fullmatch(r"http://127\.0\.0\.1:\d+/v1", ready.get("api", "")):
        try:
            with urlopen(ready["api"] + "/models", timeout=0.3):
                return True
        except (OSError, ValueError):
            pass
    return False


def register_joined(root, profile, ca, cert, key, seeds):
    profile = profile.expanduser().resolve()
    descriptor = read_json(profile / "cluster.json")
    if not isinstance(descriptor, dict) or not isinstance(descriptor.get("cluster"), dict):
        raise ValueError("Join the cluster first, then pass the joined profile directory to --joined-state.")
    cluster = descriptor["cluster"]
    if not re.fullmatch(r"[0-9a-f]{64}", cluster.get("id", "")) or not cluster.get("name"):
        raise ValueError("The joined profile does not have a cluster name and ID.")
    if not all(path and path.expanduser().is_file() for path in (ca, cert, key)):
        raise ValueError("Register the joined profile with --peer-ca, --peer-cert, and --peer-key.")
    settings = dict(name=cluster["name"], profile=str(profile), seeds=seeds,
                    ca=str(ca.expanduser().resolve()), cert=str(cert.expanduser().resolve()),
                    key=str(key.expanduser().resolve()))
    state = root / ("joined-" + cluster["id"])
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    marker = state / ("joined-" + secrets.token_hex(6) + ".tmp")
    marker.write_text(json.dumps(settings))
    marker.replace(state / "joined.json")


@dataclass
class Run:
    state: Path
    log: Path
    process: subprocess.Popen
    name: str
    marker_version: int | None = None
    stopping: bool = False

    def ready(self):
        marker = self.state / "ready.json"
        try:
            if marker.stat().st_mtime_ns != self.marker_version:
                return read_json(marker)
        except FileNotFoundError:
            pass

    def log_tail(self):
        with self.log.open("rb") as stream:
            stream.seek(max(0, stream.seek(0, 2) - 4096))
            return stream.read().decode(errors="replace")


class Setup:
    def __init__(self, launcher, root, state, bundle, python, library, partitioner, clean_observability, *, embedded=False):
        self.launcher = launcher
        self.root = root
        self.state = state
        self.bundle = bundle
        self.python = python
        self.library = library
        self.partitioner = partitioner
        self.clean_observability = clean_observability
        self.token = secrets.token_urlsafe(32)
        self.public_url = ""
        root.mkdir(mode=0o700, parents=True, exist_ok=True)
        self.authorization = None
        if not embedded and os.environ.get("MESH_LOCAL_UI_NO_AUTH") != "1":
            self.authorization = self.load_authorization(root / "admin.token")
        self.run = None
        self.preparation = None
        self.closed = False
        self.lock = Lock()

    @staticmethod
    def load_authorization(token_path):
        try:
            fd = os.open(token_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        except FileExistsError:
            pass
        else:
            with os.fdopen(fd, "w") as output:
                output.write(secrets.token_urlsafe(32) + "\n")
        fd = os.open(token_path, os.O_RDONLY | os.O_NOFOLLOW)
        with os.fdopen(fd) as source:
            info = os.fstat(source.fileno())
            password = source.read(256).strip()
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or len(password) < 24:
            raise ValueError("Setup portal requires a private admin.token file")
        return "Basic " + base64.b64encode(f"mesh:{password}".encode()).decode()

    def cluster_setup(self, name, bundle):
        name = name.strip()
        if not name or len(name) > 80 or not name.isprintable():
            raise ValueError("Enter a printable cluster name of up to 80 characters.")
        bundle = Bundle.read(Path(bundle.strip()).expanduser()).path.resolve()
        alias = "qwen3" if bundle.resolve() == self.bundle.resolve() else bundle.name
        return {"name": name, "bundle": str(bundle), "model": alias, "python": str(self.python.absolute())}

    def new_state(self):
        state = self.state or self.root / ("cluster-" + secrets.token_hex(6))
        if state.exists():
            raise ValueError("This state directory already exists. Select a new path with --state.")
        if self.state and not state.parent.is_dir():
            raise ValueError("The parent of the state directory must exist.")
        return state

    def save(self, name, bundle):
        settings = self.cluster_setup(name, bundle)
        with self.lock:
            if self.closed:
                raise ValueError("The setup portal is shutting down.")
            state = self.new_state()
            state.mkdir(mode=0o700)
            marker = state / "draft.json.tmp"
            try:
                marker.write_text(json.dumps({**settings, "id": secrets.token_hex(16)}))
                marker.replace(state / "draft.json")
            except OSError:
                marker.unlink(missing_ok=True)
                state.rmdir()
                raise
            return state

    def start_command(self, settings):
        return ["up", "--name", settings["name"], "--bundle", settings["bundle"], "--python", settings["python"],
                "--model", settings["model"], "--api-port", "0", "--grafana-port", "0", "--no-sample"]

    def start(self, name, bundle, *, origin=""):
        settings = self.cluster_setup(name, bundle)
        with self.lock:
            state = self.new_state()
            self.launch(state, settings["name"], self.start_command(settings), origin)

    def launch(self, state, name, command, origin):
        if self.closed:
            raise ValueError("The setup portal is shutting down.")
        if self.run and self.run.process.poll() is None:
            raise ValueError("Stop the current cluster before starting another.")
        if any(launcher_active(saved) for saved, _, _ in self.saved()):
            raise ValueError("Stop the current cluster before starting another.")
        self.root.mkdir(mode=0o700, exist_ok=True)
        state_marker = state / "ready.json"
        version = state_marker.stat().st_mtime_ns if state_marker.exists() else None
        log = self.root / ("launcher-" + secrets.token_hex(6) + ".log")
        args = [sys.executable, self.launcher, "--state", state, *command]
        url = origin or self.public_url
        with log.open("w") as stream:
            print(f"State: {state}", file=stream, flush=True)
            process = subprocess.Popen(list(map(str, args)), stdout=stream,
                                       stderr=subprocess.STDOUT, start_new_session=True,
                                       env={**os.environ, "MESH_SETUP_URL": url,
                                            "MESH_CLUSTER_URL": url + cluster_url(state)})
        self.run = Run(state, log, process, name, version)

    def saved(self):
        candidates = list(self.root.glob("cluster-*")) + [self.root.parent / "cluster"]
        if self.state:
            candidates.append(self.state)
        for state in sorted(set(candidates)):
            if (state / "demo.json").is_file():
                descriptor = read_json(state / "author/cluster.json")
                if descriptor:
                    yield state, descriptor["cluster"]["name"], "resume"
                    continue
            draft = read_json(state / "draft.json")
            if draft:
                yield state, draft["name"], "draft"
        for state in sorted(self.root.glob("joined-*")):
            entry = read_json(state / "joined.json")
            if entry:
                yield state, entry["name"], "connect"

    def resume(self, index, *, origin=""):
        with self.lock:
            state, name, command = next((entry for entry in self.saved() if str(entry[0]) == index), (None, None, None))
            if state is None:
                raise ValueError("This saved cluster is unavailable.")
            if launcher_active(state):
                raise ValueError("This cluster is already running.")
            args = self.start_command(read_json(state / "draft.json")) if command == "draft" else [command]
            self.launch(state, name, args, origin)

    def owned_cluster(self, index):
        for state, name, command in self.saved():
            if str(state) == index and command == "draft" and not state.is_symlink():
                draft = read_json(state / "draft.json")
                if draft and draft.get("id"):
                    return state, name, draft["id"]
            if str(state) == index and command == "resume" and not state.is_symlink():
                descriptor = read_json(state / "author/cluster.json")
                if descriptor and descriptor["cluster"].get("id"):
                    return state, name, descriptor["cluster"]["id"]
        raise ValueError("This saved cluster is unavailable.")

    def cluster_running(self, state):
        active = self.run
        return (active is not None and active.state == state and active.process.poll() is None) or launcher_active(state)

    def delete_cluster(self, index, cluster_id):
        with self.lock:
            state, _, saved_id = self.owned_cluster(index)
            if cluster_id != saved_id:
                raise ValueError("The saved cluster changed. Review it before deleting.")
            if self.cluster_running(state):
                raise ValueError("Stop the cluster before deleting it.")
            # Use the launcher's lock so a separate CLI resume cannot race the move.
            with (state / ".launcher.lock").open("a") as lock:
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError as err:
                    raise ValueError("Stop the cluster before deleting it.") from err
                if (state / "demo.json").exists() or (state / ".compose-project").exists():
                    self.clean_observability(state)
                state_path = state.resolve()
                for log in self.root.glob("launcher-*.log"):
                    if log.is_symlink() or not log.is_file():
                        continue
                    with log.open(errors="replace") as stream:
                        matches = any(Path(line.removeprefix("State: ").rstrip("\r\n")).resolve() == state_path
                                      for line in stream if line.startswith("State: "))
                    if matches or (self.run and self.run.state == state and self.run.log == log):
                        log.unlink(missing_ok=True)
                shutil.rmtree(state)
            if self.run and self.run.state == state:
                self.run = None

    def prepare(self, name, source, revision, stages):
        with self.lock:
            if self.closed or (self.preparation and self.preparation.process.poll() is None):
                raise ValueError("Wait for the current model preparation to finish.")
            self.root.mkdir(mode=0o700, exist_ok=True)
            log = self.root / ("prepare-" + secrets.token_hex(6) + ".log")
            output, proc = prepare_bundle(self.partitioner, self.library, name, source, revision, stages, log)
            self.preparation = Run(output, log, proc, output.name)

    def add_bundle(self, source):
        with self.lock:
            if self.closed:
                raise ValueError("The setup portal is shutting down.")
            return import_bundle(self.library, source)

    def stop(self, index=""):
        with self.lock:
            if index and (not self.run or str(self.run.state) != index):
                raise ValueError("This cluster is not running through this portal.")
            if self.run and self.run.process.poll() is None and not self.run.stopping:
                self.run.stopping = True
                self.run.process.terminate()

    def select_model(self, model, index=""):
        with self.lock:
            active = self.run
            if not active or active.stopping or active.process.poll() is not None or not active.ready():
                raise ValueError("Start a local cluster first.")
            if index and str(active.state) != index:
                raise ValueError("This cluster is no longer active.")
            if not (active.state / "local-workers.json").exists():
                raise ValueError("This cluster has no managed local workers.")
            if model and model not in downloadable_models(active.state):
                raise ValueError("Choose an approved downloadable staged model.")
            marker = active.state / "local-model.tmp"
            marker.write_text(json.dumps({"model": model, "request": secrets.token_hex(8)}))
            marker.replace(active.state / "local-model.json")

    def close(self):
        with self.lock:
            self.closed = True
            run = self.run
            preparation = self.preparation
        if run and run.process.poll() is None:
            if not run.stopping:
                run.process.terminate()
            try:
                run.process.wait(timeout=55)
            except subprocess.TimeoutExpired:
                print(f"Cluster shutdown is still in progress. See {run.log}", file=sys.stderr)
        if preparation and preparation.process.poll() is None:
            preparation.process.terminate()
            try:
                preparation.process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                print(f"Model preparation is still shutting down. See {preparation.log}", file=sys.stderr)


def cluster_links(info):
    links = [link(info["status"] + "#mesh-chat-title", "Test chat", style="button"),
             link(info["status"], "Cluster status", style="button secondary")]
    if info.get("catalog"):
        links.append(link(info["catalog"], "Model catalog", style="button secondary"))
    if info.get("members"):
        links.append(link(info["members"], "Members and invites", style="button secondary"))
    if info.get("grafana"):
        links.append(link(info["grafana"], "Grafana dashboard", style="button secondary"))
    return "".join(links)


def cluster_url(state):
    return "/cluster?" + urlencode({"state": state})


def delete_link(state):
    query = urlencode({"state": str(state)})
    return link(f"/delete-cluster?{query}", "Delete cluster", style="text-danger")


def delete_view(setup, index):
    state, name, cluster_id = setup.owned_cluster(index)
    if setup.cluster_running(state):
        return (f'<section><p>Stop <strong>{escape(name)}</strong> before deleting it.</p>'
                '<a href="/">Back to clusters</a></section>')
    return f"""
<form class="wide" method="post" action="/delete-cluster">
  {hidden("token", setup.token)}{hidden("state", state)}{hidden("cluster_id", cluster_id)}
  <p>Permanently delete <strong>{escape(name)}</strong> from this Mac? This removes its
     catalog, cluster keys, cached stages, logs, metrics, and traces.</p>
  <div class="actions"><button class="danger" type="submit">Delete cluster</button><a href="/">Cancel</a></div>
</form>
"""


def downloadable_models(state):
    catalog = read_json(state / "author/catalog.json") or {}
    return [model["alias"] for model in catalog.get("catalog", {}).get("models", [])
            if model.get("hub_repo") or model.get("artifact_url")]


def local_worker_details(active):
    status = read_json(active.state / "local-workers.json")
    if not status:
        return None
    request = read_json(active.state / "local-model.json")
    queued = request is not None and request != status.get("request")
    return dict(pending=queued or status["phase"] in ("Preparing", "Loading"),
                message="Switch requested" if queued else f'{status["phase"]} {status["model"]}'.strip(),
                model=status["model"], error=status["error"], log=active.log_tail() if status["error"] else "",
                options=downloadable_models(active.state))


def local_worker_view(setup, active):
    details = local_worker_details(active)
    if not details:
        return "", False
    model = details["model"]
    message = escape(details["message"])
    pending = details["pending"]
    error = ""
    if details["error"]:
        error = (f'<p role="alert">{escape(details["error"])}</p>'
                 f'<details><summary>Worker launcher log</summary><pre>{escape(details["log"])}</pre></details>')
    options = "".join(f'<option value="{escape(alias, quote=True)}">{escape(alias)}</option>'
                      for alias in details["options"])
    controls = "" if pending else f"""
      <div class="cluster-controls">
        <form class="worker-select" method="post" action="/local-model">
          {hidden("token", setup.token)}{hidden("state", active.state)}{hidden("details", "1")}
          <label for="local-model">Approved staged model</label>
          <select id="local-model" name="model" required>{options}</select>
          <button type="submit">Serve model locally</button>
        </form>
        {action("/local-model", "Offload local model", setup.token, model="", state=active.state, details="1") if model else ""}
      </div>
    """
    return f'<section><h3>Local workers</h3><p role="status">{message}</p>{error}{controls}</section>', pending


@dataclass
class ClusterEntry:
    state: Path
    name: str
    command: str
    status: str
    info: dict | None = None
    run: Run | None = None

    @property
    def busy(self):
        return self.status in ("Starting", "Stopping", "Connecting", "Disconnecting")

    @property
    def url(self):
        return cluster_url(self.state)

    def operation(self):
        if self.run and self.status in ("Online", "Connected", "Starting", "Connecting"):
            return "/stop", "Disconnect" if self.command == "connect" else "Stop"
        if self.status in ("Stopped", "Disconnected", "Startup failed") and self.command:
            return "/resume", "Connect" if self.command == "connect" else "Start"
        return "", ""

    def row(self):
        path, label = self.operation()
        return dict(name=self.name, state=str(self.state), status=self.status, url=self.url,
                    online=bool(self.info), busy=self.busy, path=path, label=label,
                    role="Joined" if self.command == "connect" else "Owner", tools=self.info)

    def control(self, token, details=False):
        path, label = self.operation()
        if not path:
            return ""
        fields = {"state": self.state}
        if details:
            fields["details"] = "1"
        return action(path, label, token, **fields)


def cluster_entries(setup):
    saved = {state: (name, command) for state, name, command in setup.saved()}
    run = setup.run
    if run and run.state not in saved:
        saved[run.state] = (run.name, "")
    for state, (name, command) in sorted(saved.items(), key=lambda item: item[1][0].casefold()):
        managed = run if run and run.state == state else None
        joined = command == "connect"
        info = None
        if managed and managed.process.poll() is None:
            if managed.stopping:
                status = "Disconnecting" if joined else "Stopping"
            else:
                info = managed.ready()
                status = ("Connected" if joined else "Online") if info else ("Connecting" if joined else "Starting")
        elif launcher_active(state):
            managed = None
            info = read_json(state / "ready.json")
            status = ("Connected" if joined else "Online") if info else ("Connecting" if joined else "Starting")
        elif managed and managed.process.returncode and not managed.stopping:
            status = "Startup failed"
        else:
            status = "Disconnected" if joined else "Stopped"
        yield ClusterEntry(state, name, command, status, info, managed)


def cluster_badge(entry):
    style = "pill online" if entry.info else "pill"
    return f'<span class="{style}" role="status">{entry.status}</span>'


def clusters_view(setup):
    entries = list(cluster_entries(setup))
    rows = []
    for entry in entries:
        role = "Joined" if entry.command == "connect" else "Owner"
        rows.append(f'<li class="cluster-row"><div class="cluster-row-name">{link(entry.url, entry.name)}'
                    f'<span class="muted">{role}</span></div>{cluster_badge(entry)}'
                    f'<div class="actions">{entry.control(setup.token)}</div></li>')
    listing = '<ul class="cluster-list">' + "".join(rows) + '</ul>' if rows else '<p>No clusters saved on this device.</p>'
    return listing + f'<div class="actions">{link("/join", "Join with an invite")}</div>', any(e.busy for e in entries)


def selected_cluster(setup, index):
    entry = next((entry for entry in cluster_entries(setup) if str(entry.state) == index), None)
    if entry is None:
        raise ValueError("This saved cluster is unavailable.")
    return entry


def cluster_details(setup, entry):
    result = dict(entry.row(), token=setup.token)
    if entry.info and entry.run:
        result["workers"] = local_worker_details(entry.run)
    elif entry.info:
        result["description"] = "This cluster is running in another launcher."
    elif entry.status == "Startup failed":
        result["startup_log"] = entry.run.log_tail()
    elif not entry.busy:
        result["description"] = "Start or connect to this cluster to open its catalog and test inference."
    if entry.command in ("resume", "draft") and not entry.state.is_symlink():
        result["delete_url"] = "/delete-cluster?" + urlencode({"state": entry.state})
    return result


def cluster_view(setup, index):
    entry = selected_cluster(setup, index)
    refresh = entry.busy
    content = f'<div class="actions">{cluster_badge(entry)}{entry.control(setup.token, details=True)}</div>'
    if entry.info:
        info = entry.info
        content += (f'<section><h2>Cluster tools</h2><div class="actions">{cluster_links(info)}</div></section>'
                    f'<section><h2>Access</h2><p>OpenAI API <code>{escape(info["api"])}</code></p>'
                    f'<details><summary>Local state</summary><code>{escape(str(entry.state))}</code></details></section>')
        if entry.run:
            workers, refresh = local_worker_view(setup, entry.run)
            content += workers
        else:
            content += '<p class="muted">This cluster is running in another launcher.</p>'
    elif entry.status == "Startup failed":
        content += (f'<details><summary>Startup log</summary><pre>{escape(entry.run.log_tail())}</pre></details>')
    elif not entry.busy:
        content += '<p>Start or connect to this cluster to open its catalog and test inference.</p>'
    if entry.command in ("resume", "draft") and not entry.state.is_symlink():
        content += f'<section><h2>Manage cluster</h2>{delete_link(entry.state)}</section>'
    return entry.name, content, refresh


def new_view(setup, name, bundle):
    bundles = available_bundles(setup.library, setup.bundle)
    options = []
    for item in bundles:
        selected = " selected" if str(item.path) == bundle else ""
        options.append(f'<option value="{escape(str(item.path), quote=True)}"{selected}>'
                       f'{escape(item.path.name)} · {escape(item.architecture)} · {item.stages} stages</option>')
    if not options:
        options.append('<option value="">Choose a bundle path below</option>')
    return f"""
<form class="wide" method="post" action="/save">
  {hidden("token", setup.token)}
  <label for="cluster-name">Cluster name</label>
  <input id="cluster-name" name="name" maxlength="80" value="{escape(name, quote=True)}" required>
  <label for="bundle">Prepared model</label>
  <select id="bundle" name="bundle">{"".join(options)}</select>
  <div class="actions"><a href="/models/add">Add a model to the library</a></div>
  <details>
    <summary>Use a bundle from another folder</summary>
    <label for="custom">Absolute bundle directory</label>
    <input id="custom" name="custom" placeholder="/path/to/prepared-bundle">
  </details>
  <p class="muted">The cluster is saved stopped. Start it from your cluster list when ready.</p>
  <button type="submit">Create cluster</button>
</form>
"""


def render(setup, page, error="", name="", bundle="", fields=None, notice="", index=""):
    refresh = False
    button = ""
    if page == "new":
        title = "Create cluster"
        content = new_view(setup, name, bundle)
    elif page == "join":
        title = "Join a cluster"
        content = '''<section>
  <h2>Import your invite in Mesh home</h2>
  <p>On the device you want to join, start the Mesh portal if it is closed.</p>
  <pre><code>bash scripts/start-portal.sh</code></pre>
  <p>Have the invite file and trusted cluster ID from the owner ready.</p>
  <div class="actions"><a href="http://127.0.0.1:8086/enroll" class="button">Open enrollment</a></div>
</section>'''
    elif page == "models":
        title = "Model Library"
        content, refresh = library_view(setup, notice)
        button = link("/models/add", "Add model", style="button")
    elif page == "add":
        title = "Add model"
        content = add_view(setup, fields or {})
    elif page == "cluster":
        title, content, refresh = cluster_view(setup, index)
    elif page == "delete":
        title = "Delete cluster"
        content = delete_view(setup, index)
    else:
        title = "Clusters"
        content, refresh = clusters_view(setup)
        button = link("/new", "Create cluster", style="button")
        if notice:
            content = f'<p role="status">{escape(notice)}</p>' + content
    return page_shell(page, title, content, button, error, refresh)


def serve_portal(port, launcher, root, state, bundle, python, library, partitioner, clean_observability, *, socket_path=None):
    embedded = socket_path is not None
    setup = Setup(launcher, root, state, bundle, python, library, partitioner, clean_observability, embedded=embedded)
    if embedded and socket_path.parent.stat().st_mode & 0o077:
        raise ValueError("The embedded launcher socket must be in a private directory.")
    get_pages = {"/": "clusters", "/new": "new", "/join": "join", "/models": "models"}

    class Handler(BaseHTTPRequestHandler):
        def local_host(self):
            host = self.headers.get("Host", "").lower()
            if not embedded:
                port = self.server.server_port
                return host in (f"127.0.0.1:{port}", f"localhost:{port}")
            try:
                parsed = urlsplit("http://" + host)
                if not parsed.port or parsed.path or parsed.query or parsed.fragment or parsed.username is not None:
                    return False
                return parsed.hostname == "localhost" or ip_address(parsed.hostname).is_loopback
            except ValueError:
                return False

        def administrator(self):
            if setup.authorization is None:
                return True
            if secrets.compare_digest(self.headers.get("Authorization", "").encode(), setup.authorization.encode()):
                return True
            self.send_response(HTTPStatus.UNAUTHORIZED)
            self.send_header("WWW-Authenticate", 'Basic realm="Mesh setup"')
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            return False

        def page(self, view, code=HTTPStatus.OK, **values):
            page = render(setup, view, **values).encode()
            self.send_response(code)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Content-Length", str(len(page)))
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Security-Policy",
                             "default-src 'none'; script-src 'self'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
            self.end_headers()
            self.wfile.write(page)

        def json_response(self, value):
            body = json.dumps(value).encode()
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if not self.local_host():
                self.send_error(HTTPStatus.FORBIDDEN)
                return
            if not self.administrator():
                return
            request = urlsplit(self.path)
            if embedded and request.path == "/entries":
                self.json_response({"token": setup.token, "rows": [entry.row() for entry in cluster_entries(setup)]})
            elif embedded and request.path == "/entry":
                index = parse_qs(request.query).get("state", [""])[0]
                try:
                    entry = selected_cluster(setup, index)
                except ValueError:
                    self.send_error(HTTPStatus.NOT_FOUND)
                    return
                self.json_response(cluster_details(setup, entry))
            elif request.path in ("/assets/app.css", "/assets/theme.js"):
                if request.path.endswith(".js"):
                    path, content_type = THEME_SCRIPT, "text/javascript"
                else:
                    path, content_type = STYLESHEET, "text/css"
                body = path.read_bytes()
                self.send_response(HTTPStatus.OK)
                self.send_header("Content-Type", f"{content_type}; charset=utf-8")
                self.send_header("Content-Length", str(len(body)))
                self.send_header("X-Content-Type-Options", "nosniff")
                self.end_headers()
                self.wfile.write(body)
            elif request.path in ADD_PATHS:
                self.page("add")
            elif request.path in ("/cluster", "/delete-cluster"):
                index = parse_qs(request.query).get("state", [""])[0]
                try:
                    self.page("cluster" if request.path == "/cluster" else "delete", index=index)
                except ValueError as err:
                    self.page("clusters", HTTPStatus.NOT_FOUND, error=str(err))
            elif request.path in get_pages:
                query = parse_qs(request.query)
                notice = ""
                if request.path == "/" and query.get("deleted") == ["1"]:
                    notice = "Cluster deleted from this Mac."
                elif request.path == "/models" and query.get("added") == ["1"]:
                    notice = "Bundle added to your library."
                self.page(get_pages[request.path], bundle=query.get("bundle", [""])[0],
                          notice=notice)
            else:
                self.send_error(HTTPStatus.NOT_FOUND)

        def do_POST(self):
            if not self.local_host():
                self.send_error(HTTPStatus.FORBIDDEN)
                return
            origin = self.headers.get("Origin")
            if (origin and origin != "http://" + self.headers["Host"]) or self.headers.get("Sec-Fetch-Site") == "cross-site":
                self.send_error(HTTPStatus.FORBIDDEN)
                return
            if not self.administrator():
                return
            if self.path not in ("/save", "/start", "/resume", "/prepare", "/import-bundle", "/local-model", "/stop", "/delete-cluster"):
                self.send_error(HTTPStatus.NOT_FOUND)
                return
            self.connection.settimeout(5)
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 8192:
                    raise ValueError
                raw = parse_qs(self.rfile.read(length).decode(), keep_blank_values=True, max_num_fields=6)
                form = {key: values[0] for key, values in raw.items()}
                token = form["token"]
            except (ValueError, KeyError):
                self.send_error(HTTPStatus.BAD_REQUEST)
                return
            if not secrets.compare_digest(token.encode(), setup.token.encode()):
                self.send_error(HTTPStatus.FORBIDDEN)
                return
            name = form.get("name", "")
            bundle = form.get("custom") or form.get("bundle", "")
            view = "clusters"
            public_origin = "http://" + self.headers["Host"] if embedded else ""
            index = form.get("state", "")
            location = cluster_url(index) if index and form.get("details") else "/"
            try:
                if self.path == "/save":
                    view = "new"
                    state = setup.save(name, bundle)
                    location = cluster_url(state)
                elif self.path == "/start":
                    view = "new"
                    setup.start(name, bundle, origin=public_origin)
                elif self.path == "/resume":
                    setup.resume(form.get("state", ""), origin=public_origin)
                elif self.path == "/delete-cluster":
                    setup.delete_cluster(form.get("state", ""), form.get("cluster_id", ""))
                    location = "/?deleted=1"
                elif self.path == "/local-model":
                    setup.select_model(form.get("model", ""), index)
                elif self.path == "/prepare":
                    view = "add"
                    location = "/models"
                    source = form.get("source", "").strip()
                    local = Path(source).expanduser().is_absolute()
                    mode = form.get("mode", "checkpoint" if local else "hub")
                    if mode not in ("hub", "checkpoint") or (mode == "checkpoint") != local:
                        raise ValueError("Choose the matching source for this checkpoint: a Hugging Face model or an absolute local folder.")
                    setup.prepare(name, source, form.get("revision", ""), form.get("stages", ""))
                elif self.path == "/import-bundle":
                    view = "add"
                    setup.add_bundle(form.get("source", ""))
                    location = "/models?added=1"
                else:
                    setup.stop(index)
            except (OSError, ValueError) as err:
                self.page(view, HTTPStatus.CONFLICT, error=str(err), name=name, bundle=bundle, fields=form)
                return
            self.send_response(HTTPStatus.SEE_OTHER)
            self.send_header("Location", location)
            self.end_headers()

        def log_message(self, *args):
            pass

    listener = ThreadingUnixStreamServer(str(socket_path), Handler) if embedded else ThreadingHTTPServer(("127.0.0.1", port), Handler)
    with listener:
        if not embedded:
            setup.public_url = f"http://127.0.0.1:{listener.server_port}"
            print(f"Setup portal: {setup.public_url}/", flush=True)
        try:
            listener.serve_forever()
        finally:
            setup.close()
