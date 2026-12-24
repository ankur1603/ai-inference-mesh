"""Exercise the shipping enrollment client against a private loopback owner."""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from time import monotonic

REPO = Path(__file__).resolve().parents[2]
APP_ID = "local.ankur.MeshWorker.EnrollmentTest"


from check_simulator_support import owner_line, stop_owner, wait_for_state


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("app", type=Path)
    parser.add_argument("--device", default="booted")
    args = parser.parse_args()
    sim = ["xcrun", "simctl"]
    with TemporaryDirectory(prefix="mesh-ios-enroll-") as temporary, ExitStack() as resources:
        root = Path(temporary)
        executable = root / "issuer"
        subprocess.run(["go", "build", "-o", executable, "./ios/tests/enrollmentfixture"],
                       cwd=REPO, check=True, timeout=90)
        subprocess.run(sim + ["install", args.device, str(args.app)], check=True)
        container = Path(subprocess.check_output(
            sim + ["get_app_container", args.device, APP_ID, "data"], text=True).strip())
        fixture = container / "Documents/EnrollmentFixture"
        fixture.mkdir(parents=True, exist_ok=True)
        invite = fixture / "invite.json"
        owner = subprocess.Popen([executable, invite], text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        resources.callback(stop_owner, owner)
        started = json.loads(owner_line(owner))
        cluster = started["cluster"]
        assert len(cluster) == 64
        (fixture / "peer-address").write_text(started["peer"])
        trusted = fixture / "cluster-id"
        launch = sim + ["launch", "--terminate-running-process", args.device, APP_ID, "--enrollment-fixture"]
        resources.callback(subprocess.run, sim + ["terminate", args.device, APP_ID], check=False)

        # Use an isolated app identifier and rotate the fixture directory on
        # reruns. No system or user enrollment is overwritten.
        membership = fixture / "membership"
        if membership.exists():
            membership.rename(fixture / ("prior-" + str(monotonic().hex())))
        for key in ("error", "status"):
            (fixture / key).unlink(missing_ok=True)
        trusted.write_text(cluster)
        subprocess.run(launch, check=True)
        wait_for_state(fixture, "pending")
        assert not (membership / "enrolled-peer.pem").exists()
        before = json.loads((membership / "enrollment.json").read_text())
        assert before["request"]["platform"] == "ios/arm64"

        owner.stdin.write("approve-fixture\n")
        owner.stdin.flush()
        assert owner_line(owner) == "approved"
        wait_for_state(fixture, "authenticated")
        certificate = membership / "enrolled-peer.pem"
        assert certificate.is_file() and (membership / "enrolled-ca.pem").is_file()
        assert json.loads((membership / "cluster.json").read_text())["cluster"]["id"] == cluster

        (fixture / "status").unlink()
        subprocess.run(launch, check=True)
        wait_for_state(fixture, "authenticated")
        after = json.loads((membership / "enrollment.json").read_text())
        assert after["claim"] == before["claim"] and after["request"]["csr"] == before["request"]["csr"]
        print("iOS enrollment passed · pinned TLS, private approval, certificate installation, identity reuse and authenticated Mesh QUIC status")


if __name__ == "__main__":
    main()
