"""Exercise portal enrollment, staged model placement, and chat on one Mac."""

import argparse
import base64
from contextlib import ExitStack
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import tempfile
from threading import Thread
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import Request, urlopen
from urllib.parse import urlsplit

ADMIN = {}


def wait(check, message, seconds=90):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        try:
            result = check()
            if result:
                return result
        except (HTTPError, URLError, json.JSONDecodeError):
            pass
        time.sleep(0.25)
    raise AssertionError(message)


def fetch(url, data=None, kind=None):
    headers = {"Content-Type": kind} if kind else {}
    parsed = urlsplit(url)
    if parsed.netloc in ADMIN and not parsed.path.startswith("/v1/"):
        headers["Authorization"] = ADMIN[parsed.netloc]
    with urlopen(Request(url, data, headers), timeout=20) as response:
        return response.read()


def token(html):
    return re.search(rb'name="token" value="([^"]+)"', html)[1].decode()


def form(url, fields):
    return fetch(url, urlencode(fields).encode(), "application/x-www-form-urlencoded")


def enroll(url, invite, name="", cluster="", refresh=False):
    page = fetch(url if refresh else url + "?" + urlencode({"cluster_id": cluster}))
    if refresh:
        fields = {"token": token(page), "action": "refresh"}
    else:
        pinned_id = re.search(rb'type="hidden" name="cluster_id" value="([^"]+)"', page)[1].decode()
        assert pinned_id == cluster
        fields = {"token": token(page), "cluster_id": pinned_id, "name": name,
                  "disk": "2048", "memory_preset": "custom", "weights": "1024", "cpu_preset": "light"}
    multipart_form(url, fields, invite)


def multipart_form(url, fields, invite=None):
    boundary = "mesh-portal-mlx-test"
    parts = [f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n{value}\r\n'.encode()
             for name, value in fields.items()]
    if invite is not None:
        parts.extend([
            f'--{boundary}\r\nContent-Disposition: form-data; name="invite"; filename="cluster.mesh-invite"\r\n'
            'Content-Type: application/json\r\n\r\n'.encode(),
            invite, b"\r\n",
        ])
    parts.append(f"--{boundary}--\r\n".encode())
    fetch(url, b"".join(parts), f"multipart/form-data; boundary={boundary}")


def ports(count):
    with ExitStack() as stack:
        listeners = [stack.enter_context(socket.socket()) for _ in range(count)]
        for listener in listeners:
            listener.bind(("127.0.0.1", 0))
        return [listener.getsockname()[1] for listener in listeners]


class ArtifactServer(SimpleHTTPRequestHandler):
    def log_message(self, *_args):
        pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path, required=True, help="A prepared MLX stage bundle")
    parser.add_argument("--python", help="override the Python installation with mlx and mlx-lm")
    parser.add_argument("--mesh", type=Path, help="use a prebuilt Mesh binary and run outside the checkout")
    parser.add_argument("--rebind", help="A second IP assigned to this Mac, for testing an owner address change")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="mesh-portal-mlx-") as temp, ExitStack() as stack:
        root = Path(temp)
        binary = args.mesh.resolve() if args.mesh else root / "mesh"
        python = args.python or (None if args.mesh else ".venv/bin/python")
        if not args.mesh:
            subprocess.run(["go", "build", "-o", binary, "./cmd/mesh"], check=True)
        bundle = root / "bundle"
        shutil.copytree(args.bundle, bundle)
        subprocess.run([binary, "cluster", "index-bundle", "-dir", bundle], check=True)
        stage_count = json.loads((bundle / "bundle-manifest.json").read_text())["stage_count"]
        artifacts = ThreadingHTTPServer(("127.0.0.1", 0), partial(ArtifactServer, directory=bundle))
        Thread(target=artifacts.serve_forever, daemon=True).start()
        stack.callback(artifacts.server_close)
        stack.callback(artifacts.shutdown)
        artifact_origin = f"http://127.0.0.1:{artifacts.server_port}"

        portal_processes = {}

        def launch(name, *options):
            log_path = root / f"{name}.log"
            log = stack.enter_context(log_path.open("w"))
            runtime = ["-mlx-python", str(Path(python).absolute())] if python else []
            process = subprocess.Popen([
                binary, "portal", "-dir", root / name, "-listen", "127.0.0.1:0",
                *runtime, "-llama-server", root / "uninstalled-llama", *options,
            ], cwd=root if args.mesh else None, stdout=log, stderr=log,
                env=dict(os.environ, MESH_ARTIFACT_ORIGINS=artifact_origin))

            def stop(interrupt=False):
                if process.poll() is None:
                    process.send_signal(signal.SIGINT if interrupt else signal.SIGTERM)
                    try:
                        process.wait(timeout=10 if interrupt else 25)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait()
                        if interrupt:
                            raise AssertionError(f"{name} did not shut down after Ctrl+C")
                if process.returncode != 0:
                    print(log_path.read_text())
                    if interrupt:
                        raise AssertionError(f"{name} returned {process.returncode} after Ctrl+C")

            portal_processes[name] = stop
            stack.callback(stop)
            url = wait(lambda: re.search(r"at (http://127\.0\.0\.1:\d+)/", log_path.read_text()),
                       f"{name} portal failed to start")[1]
            password = (root / name / "admin.token").read_text().strip()
            ADMIN[urlsplit(url).netloc] = "Basic " + base64.b64encode(f"mesh:{password}".encode()).decode()
            return url

        discovery_port, enroll_port = ports(2)
        owner = launch("owner", "-discovery-port", str(discovery_port), "-enroll-port", str(enroll_port))
        home = fetch(owner + "/")
        assert b"Create cluster" in home and b"Join cluster" in home and b"Test chat" not in home
        create = owner + "/create"
        form(create, {"token": token(fetch(create)), "name": "Portal MLX smoke", "mode": "public",
                      "ip": "127.0.0.1", "disk": "4096"})
        def download_invite():
            raw = fetch(owner + "/members/invite")
            return raw if json.loads(raw) else None

        invite = wait(download_invite, "No invitation was issued")
        home = fetch(owner + "/")
        assert b' href="/cluster"' in home and b">Stop<" in home
        assert all(label not in home for label in (b"Model catalog", b"Manage members", b"Test chat"))
        details = fetch(owner + "/cluster")
        assert all(label in details for label in (b"Model catalog", b"Manage members", b"Test chat"))
        assert b'href="/join-worker">Join cluster<' in home
        assert b"Open Members and invites" in fetch(owner + "/join-worker")
        state = root / "owner" / "owner"
        cluster = json.loads((state / "cluster.json").read_text())["cluster"]["id"]
        editor = owner + "/catalog?source=published"
        index = artifact_origin + "/mesh-artifacts.json"
        saved = form(owner + "/catalog", {"token": token(fetch(editor)), "alias": "portal-qwen",
                                         "type": "staged", "source": "published", "manifest": index})
        assert b"Model approved" in saved, saved[-2000:]
        workers = []
        for rank in range(stage_count):
            name = f"worker-{rank}"
            url = launch(name) + "/enroll"
            enroll(url, invite, name, cluster)
            workers.append(url)

        def ready():
            status = json.loads(fetch(owner + "/catalog/status?format=json"))
            for model in status["models"]:
                if model["state"] == "Ready":
                    return model
            return None

        def worker_row(name):
            table = fetch(owner + "/members/devices")
            return next((row for row in re.findall(rb"<tr>.*?</tr>", table, flags=re.S)
                         if re.search(rb'<th scope="row">\s*' + name.encode() + rb'\s*<', row)), b"")

        def chat():
            response = json.loads(fetch(owner + "/v1/chat/completions", json.dumps({
                "model": "portal-qwen", "max_tokens": 12, "temperature": 0,
                "messages": [{"role": "user", "content": "What is the capital of France? Answer with only the city name."}],
            }).encode(), "application/json"))
            return "Paris" in response["choices"][0]["message"]["content"]

        try:
            model = wait(ready, "Portal-enrolled workers never formed a ready route")
            assert sum(len(rank["peers"]) for rank in model["stages"]) == stage_count, model
            member_base = workers[0].removesuffix("/enroll")
            member_home = fetch(member_base + "/")
            assert b' href="/cluster"' in member_home and b'href="/enroll">Join cluster<' in member_home
            assert all(label not in member_home for label in (b"Test chat", b"View enrollment", b"Manage members"))
            member_details = fetch(member_base + "/cluster")
            assert b"Test chat" in member_details and b"View enrollment" in member_details
            assert b"Manage members" not in member_details
            assert chat(), "The staged model did not return Paris"
            print(f"Portal-enrolled workers served all {stage_count} MLX stages and answered the chat request.")
            row = worker_row("worker-0")
            assert all(value in row for value in (b"Reachable", b"1 GiB", b"2 GiB", b"Live offer")), row
            enrollment_url = workers[0]
            joined_state = root / "worker-0" / "joined"
            key = joined_state / "enrolled-peer.key"
            profile = joined_state / "enrollment.json"
            original_key = key.read_bytes()
            before = json.loads(profile.read_text())
            multipart_form(enrollment_url, {"token": token(fetch(enrollment_url)), "action": "resources",
                                            "disk": "3072", "memory_preset": "custom", "weights": "1536",
                                            "cpu_preset": "light"})
            after = json.loads(profile.read_text())
            assert after["worker_resources"]["weights_mib"] == 1536
            assert all(before[field] == after[field] for field in ("cluster_id", "claim", "request", "status"))
            assert key.read_bytes() == original_key
            wait(lambda: "Joined · Worker running".encode() in fetch(enrollment_url), "Worker did not resume")
            wait(chat, "Chat did not recover after changing worker resources")
            print("The worker updated its budget and resumed serving with the same membership.")
            row = worker_row("worker-0")
            assert all(value in row for value in (b"Reachable", b"1.5 GiB", b"3 GiB", b"Live offer")), row
            if args.rebind:
                form(create, {"token": token(fetch(create)), "ip": args.rebind})
                def invite_at_new_address():
                    raw = download_invite()
                    return raw and args.rebind.encode() in raw and raw != invite
                wait(invite_at_new_address, "The owner did not issue an invitation at its new address")
                assert json.loads((state / "cluster.json").read_text())["cluster"]["id"] == cluster
                wait(chat, "Enrolled workers failed to serve after the owner changed address")
                print("The owner changed its address and existing enrolled workers served without a new invite.")
                key = root / "worker-0" / "joined" / "enrolled-peer.key"
                before = key.read_bytes()
                enroll(workers[0], download_invite(), refresh=True)
                profile = key.with_name("enrollment.json")
                assert args.rebind.encode() in profile.read_bytes()
                assert key.read_bytes() == before
                log = root / "worker-0.log"
                wait(lambda: log.read_text().count("automatic worker listening") >= 2,
                     "The refreshed worker did not restart its listener")
                wait(chat, "The requester did not recover after a worker refreshed its connection settings")
                print("An enrolled worker imported updated endpoints and kept its peer key.")

            form(owner + "/cluster/stop", {"token": token(fetch(owner + "/cluster")), "details": "1"})
            stopped = wait(lambda: (page if b">Stopped</span>" in (page := fetch(owner + "/cluster")) else None),
                           "The owner never reached Stopped")
            assert b"Manage members" not in stopped and b"Test chat" not in stopped
            assert json.loads((state / "portal-owner.json").read_text())["Stopped"]
            form(owner + "/cluster/start", {"token": token(stopped), "details": "1"})
            wait(lambda: b">Running</span>" in fetch(owner + "/cluster"), "The owner did not restart")
            assert json.loads((state / "cluster.json").read_text())["cluster"]["id"] == cluster
            wait(chat, "The requester did not recover after the cluster restarted")
            print("The owner stopped and restarted the same cluster from its details page.")
            portal_processes["worker-0"](interrupt=True)
            def worker_is_unreachable():
                row = worker_row("worker-0")
                return all(value in row for value in (b"Unreachable", b"1 GiB", b"At enrollment"))
            wait(worker_is_unreachable, "The owner did not show the stopped worker as unreachable")
            print("The worker table showed updated offers and marked a worker unreachable after Ctrl+C.")
        except Exception:
            for log in sorted(root.glob("*.log")):
                print(f"{log.name}\n{log.read_text()[-4500:]}")
            raise


if __name__ == "__main__":
    main()
