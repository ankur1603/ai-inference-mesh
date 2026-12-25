"""Run the real Mesh stage router through the iOS simulator's debug worker."""
import argparse
from base64 import b64decode, b64encode
from collections import Counter
from contextlib import ExitStack
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import socket
from socketserver import StreamRequestHandler, UnixStreamServer
from shutil import copyfileobj
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Thread
from time import monotonic, sleep

import mlx.core as mx
from mlx.utils import tree_flatten
from mlx_lm.models import qwen3
from tokenizers import Tokenizer, models, pre_tokenizers
from transformers import PreTrainedTokenizerFast

REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO / "worker"))
from framing import read_frame, write_frame


def create_bundle(root):
    config = dict(
        model_type="qwen3", hidden_size=32, head_dim=8, num_hidden_layers=3,
        num_attention_heads=4, num_key_value_heads=2, intermediate_size=64,
        vocab_size=64, max_position_embeddings=128, rms_norm_eps=1e-5,
        rope_theta=10000, tie_word_embeddings=False,
    )
    mx.random.seed(42)
    model = qwen3.Model(qwen3.ModelArgs(**config))
    weights = dict(tree_flatten(model.parameters()))
    # Use exactly representable FP16 matrices so the exporter and the MLX
    # reference compare the same weights. Keep layer norms in Float32.
    weights = {name: value.astype(mx.float16) if value.ndim == 2 else value
               for name, value in weights.items()}
    stages = [
        dict(stage=rank, start_layer=rank, end_layer=rank + 1, role=role)
        for rank, role in enumerate(("ingress", "middle", "egress"))
    ]
    (root / "bundle-manifest.json").write_text(json.dumps(dict(stage_count=3, layer_count=3, stages=stages)))
    vocab = Tokenizer(models.WordLevel({str(i): i for i in range(64)}, unk_token="0"))
    vocab.pre_tokenizer = pre_tokenizers.WhitespaceSplit()
    tokenizer = PreTrainedTokenizerFast(tokenizer_object=vocab, unk_token="0", eos_token="63",
                                        chat_template="{{ messages[0]['content'] }}")
    for rank, partition in enumerate(stages):
        directory = root / f"stage-{rank:03d}"
        directory.mkdir()
        (directory / "config.json").write_text(json.dumps(config))
        selected = {
            name: value for name, value in weights.items()
            if name.startswith(f"model.layers.{rank}.") or (
                not name.startswith("model.layers.") and rank == (0 if name.startswith("model.embed_tokens.") else 2)
            )
        }
        shard = directory / "model.safetensors"
        mx.save_safetensors(str(shard), selected)
        record = dict(name=shard.name, bytes=shard.stat().st_size, sha256=sha256(shard.read_bytes()).hexdigest())
        (directory / "partition.json").write_text(json.dumps(dict(
            **partition, stage_count=3, files=[record], runtime_tensor_names=list(selected))))
        (directory / "runtime.safetensors.index.json").write_text(json.dumps(
            dict(weight_map=dict.fromkeys(selected, shard.name))))
        if rank != 1:
            tokenizer.save_pretrained(directory)


def wait_for(path, process=None, error=None):
    for _ in range(300):
        if path.exists():
            return
        if error is not None and error.exists():
            raise RuntimeError(error.read_text())
        if process is not None and process.poll() is not None:
            raise RuntimeError(f"worker exited with status {process.returncode}")
        sleep(0.1)
    raise TimeoutError(f"{path.name} did not appear")


def stop_process(process):
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=5)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)


def start_proxy(resources, address, port, counts):
    class Forward(StreamRequestHandler):
        def handle(self):
            self.request.settimeout(12)
            with socket.create_connection(("127.0.0.1", port), timeout=10) as conn, conn.makefile("rwb") as remote:
                while True:
                    header, payload = read_frame(self.rfile)
                    if header is None:
                        return
                    write_frame(remote, header, payload)
                    remote.flush()
                    reply, activation = read_frame(remote)
                    if reply is None:
                        return
                    if reply["kind"] == "activation":
                        counts["prefill" if header.get("prefill") else "decode"] += 1
                    write_frame(self.wfile, reply, activation)
                    if reply["kind"] in ("info", "ended", "error"):
                        return

    server = resources.enter_context(UnixStreamServer(str(address), Forward))
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    resources.callback(thread.join, 3)
    resources.callback(server.shutdown)



def share_assignment(resources, assignment, downloads):
    allowed = {"/stage.assignment.json", "/stage.gguf"}

    class Download(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path not in allowed:
                self.send_error(404)
                return
            source = assignment / self.path.removeprefix("/")
            self.send_response(200)
            self.send_header("Content-Length", str(source.stat().st_size))
            self.send_header("Content-Type", "application/octet-stream")
            self.end_headers()
            with source.open("rb") as stream:
                copyfileobj(stream, self.wfile)
            downloads[self.path] += source.stat().st_size

        def log_message(self, *_):
            pass

    server = resources.enter_context(ThreadingHTTPServer(("127.0.0.1", 0), Download))
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    resources.callback(thread.join, 3)
    resources.callback(server.shutdown)
    return f"http://127.0.0.1:{server.server_port}/"


def enroll_simulator(resources, root, fixture, assignment, source, simulator, device, app_id):
    executable = root / "enrollment-owner"
    subprocess.run(["go", "build", "-o", executable, "./ios/tests/enrollmentfixture"],
                   cwd=REPO, check=True, timeout=90)
    profile = fixture.parent / "EnrollmentFixture"
    profile.mkdir(exist_ok=True)
    membership = profile / "membership"
    if membership.exists():
        membership.rename(profile / ("prior-" + monotonic().hex()))
    for name in ("status", "error"):
        (profile / name).unlink(missing_ok=True)
    from check_simulator_support import owner_line, stop_owner, wait_for_state

    owner = subprocess.Popen([executable, profile / "invite.json", root / "bundle-manifest.json",
                              assignment / "stage.mesh-stage.json", assignment, source + "stage.gguf"],
                             text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    resources.callback(stop_owner, owner)
    started = json.loads(owner_line(owner))
    (profile / "cluster-id").write_text(started["cluster"])
    (profile / "peer-address").write_text(started["peer"])
    subprocess.run(simulator + ["launch", "--terminate-running-process", device,
                                app_id, "--enrollment-fixture"], check=True)
    wait_for_state(profile, "pending")
    assert not (membership / "enrolled-peer.pem").exists()
    owner.stdin.write("approve-fixture\n")
    owner.stdin.flush()
    assert owner_line(owner) == "approved"
    wait_for_state(profile, "authenticated")
    return owner, started["credentials"]


def wait_for_discovery(owner, command, pending, error=None):
    from check_simulator_support import owner_line

    deadline = monotonic() + 25
    while monotonic() < deadline:
        if error is not None and error.exists():
            raise RuntimeError(error.read_text())
        owner.stdin.write(command + "\n")
        owner.stdin.flush()
        response = owner_line(owner)
        if response and response != pending:
            return response
        sleep(0.2)
    raise TimeoutError(f"Owner timed out waiting for {command}")

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("app", type=Path)
    parser.add_argument("--device", default="booted")
    parser.add_argument("--enrolled", action="store_true", help="serve directly over enrolled Mesh QUIC")
    parser.add_argument("--single-request", action="store_true", help="verify one request completes and withdraws the enrolled worker")
    parser.add_argument("--exporter-python", type=Path,
                        default=REPO / ".mesh-runtime/ios-tools/bin/python")
    args = parser.parse_args()
    if args.single_request and not args.enrolled:
        parser.error("--single-request requires --enrolled")
    app_id = "local.ankur.MeshWorker.RouteTest"
    simulator = ["xcrun", "simctl"]
    with TemporaryDirectory(prefix="mesh-ios-route-", dir="/tmp") as temporary, ExitStack() as resources:
        root = Path(temporary)
        create_bundle(root)
        subprocess.run(simulator + ["install", args.device, str(args.app)], check=True)
        container = Path(subprocess.check_output(
            simulator + ["get_app_container", args.device, app_id, "data"], text=True).strip())
        fixture = container / "Documents/StageFixture"
        fixture.mkdir(parents=True, exist_ok=True)
        for name in ("port", "local-worker", "error", "completed", "stage.gguf", "stage.mesh-stage.json", "trust.json",
                     "active.assignment.json", "import.assignment.json"):
            (fixture / name).unlink(missing_ok=True)
        assignment = root / "assignment"
        assignment.mkdir()
        subprocess.run([args.exporter_python.absolute(), REPO / "ios/export-stage.py", root,
                        "--rank", "1", "--out", assignment / "stage.gguf"], check=True)
        downloads = Counter()
        source = share_assignment(resources, assignment, downloads)
        resources.callback(subprocess.run, simulator + ["terminate", args.device, app_id],
                           check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        signed_path = assignment / "stage.assignment.json"
        if args.enrolled:
            owner, credentials = enroll_simulator(resources, root, fixture, assignment, source, simulator, args.device, app_id)
            (fixture / "import.assignment.json").write_bytes(signed_path.read_bytes())
            stage_log = root / "stage.log"
            launch = simulator + ["launch", "--terminate-running-process"]
            if args.single_request:
                output = resources.enter_context(stage_log.open("w"))
                console = subprocess.Popen(launch + ["--console", args.device, app_id, "--serving-fixture",
                                                     "--single-request-fixture"], stdout=output, stderr=output)
                resources.callback(stop_process, console)
            else:
                started = subprocess.check_output(launch + [args.device, app_id, "--serving-fixture"], text=True).strip()
            discovered = wait_for_discovery(owner, "find-mobile", "pending", fixture / "error")
            print(f"Owner discovered the assigned iOS rank at {discovered}", flush=True)
            env = dict(os.environ, MESH_TEST_IOS_QUIC=discovered,
                       MESH_TEST_IOS_CREDENTIALS=credentials)
            if args.single_request:
                env["MESH_TEST_IOS_SINGLE_REQUEST"] = "1"
        else:
            manifest = assignment / "stage.mesh-stage.json"
            trust = json.loads(subprocess.check_output(
                ["go", "run", "./ios/tests/assignmentfixture", root / "bundle-manifest.json",
                 manifest, assignment, source + "stage.gguf"], cwd=REPO, timeout=60))
            signed_path = assignment / "stage.assignment.json"
            original = signed_path.read_bytes()
            launch = simulator + ["launch", "--terminate-running-process", args.device,
                                  app_id, "--stage-fixture", source]

            for invalid, error_text in (
                (dict(trust, catalog_key=b64encode(bytes(32)).decode()), "catalog key does not match"),
                (dict(trust, device="0" * 64), "different cluster, model, or device"),
                (trust, "signature is invalid"),
            ):
                (fixture / "trust.json").write_text(json.dumps(invalid))
                (fixture / "error").unlink(missing_ok=True)
                if error_text == "signature is invalid":
                    envelope = json.loads(original)
                    payload = json.loads(b64decode(envelope["payload"]))
                    payload["artifact"]["rank"] = 0
                    envelope["payload"] = b64encode(json.dumps(payload).encode()).decode()
                    signed_path.write_text(json.dumps(envelope))
                subprocess.run(launch, check=True)
                wait_for(fixture / "error")
                assert error_text in (fixture / "error").read_text(), (fixture / "error").read_text()
                assert not downloads.get("/stage.gguf") and not (fixture / "port").exists()
            print("Simulator rejected wrong signer, wrong device and tampered assignment before downloading weights.",
                  flush=True)

            downloads.clear()
            signed_path.write_bytes(original)
            (fixture / "trust.json").write_text(json.dumps(trust))
            (fixture / "error").unlink()
            subprocess.run(launch, check=True)
            wait_for(fixture / "port", error=fixture / "error")
            port = int((fixture / "port").read_text())
            counts = Counter()
            mobile = root / "ios.sock"
            start_proxy(resources, mobile, port, counts)
            env = dict(os.environ, MESH_TEST_IOS_MIDDLE=str(mobile))
        for rank, role in enumerate(("INGRESS", "REFERENCE", "EGRESS")):
            address = root / f"peer{rank}.sock"
            worker = subprocess.Popen([sys.executable, REPO / "worker/mlx_worker.py",
                                       "--stage-root", root, "--stage-index", str(rank),
                                       "--socket", address])
            resources.callback(stop_process, worker)
            wait_for(address, worker)
            env[f"MESH_TEST_IOS_{role}"] = str(address)

        start = monotonic()
        subprocess.run(["go", "test", "-count=1", "-v", "./internal/peerstage",
                        "-run", "^TestIOSMiddleStageRoute$"], cwd=REPO, env=env, check=True, timeout=90)
        if args.single_request:
            try:
                wait_for(fixture / "completed", error=fixture / "error")
            except (TimeoutError, RuntimeError):
                if stage_log.exists():
                    print(stage_log.read_text(), file=sys.stderr)
                raise
            assert wait_for_discovery(owner, "check-withdrawal", "online") == "withdrawn"
            print("The single-request stage completed and withdrew while the app stayed open.")
        elif args.enrolled:
            subprocess.run(simulator + ["launch", args.device, "com.apple.Preferences"], check=True)
            assert wait_for_discovery(owner, "check-withdrawal", "online") == "withdrawn"
            resumed = subprocess.check_output(simulator + ["launch", args.device, app_id], text=True).strip()
            assert started == resumed, (started, resumed)
            assert wait_for_discovery(owner, "check-withdrawal", "online") == "withdrawn"
            print("Owner stopped discovering the backgrounded iOS stage and its old QUIC endpoint stopped responding.")
        else:
            assert counts["prefill"] >= 2 and counts["decode"] >= 2, counts
        expected = {"/stage.gguf": (assignment / "stage.gguf").stat().st_size}
        if not args.enrolled:
            expected["/stage.assignment.json"] = signed_path.stat().st_size
        assert downloads == expected, downloads
        print(f"Simulator fetched only the expected files · {dict(downloads)}")
        mode = "native enrolled QUIC" if args.enrolled else f"local fixture {dict(counts)}"
        print(f"iOS simulator route passed through Swift · {mode} · {monotonic() - start:.1f}s")


if __name__ == "__main__":
    main()
