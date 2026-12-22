"""Exercise the preview updater against a fake Homebrew without changing installed apps."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class BrewUpdate(unittest.TestCase):
    def test_updates(self):
        script = Path(__file__).with_name("brew-update.sh").read_text()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binary = root / "Mesh.app/Contents/MacOS/Mesh"
            binary.parent.mkdir(parents=True)
            binary.touch(mode=0o755)
            brew = root / "brew"
            brew.write_text("""#!/bin/bash
echo "$@" >> calls
case "$1" in
  list) [[ "$4" == ai-inference-mesh ]] || exit 1; if [[ -f updated ]]; then echo 'mesh 2'; else echo 'mesh 1'; fi ;;
  --repository) echo "$PWD/tap" ;;
  outdated) if [[ "$CASE" == upgrade* && ! -f updated ]]; then echo ai-inference-mesh; exit 1; fi ;;
  upgrade)
    [[ "$CASE" != upgrade_failed ]] || exit 1
    touch updated
    [[ "$CASE" != upgrade_maintenance ]] || exit 1 ;;
  *) exit 2 ;;
esac
""")
            brew.chmod(0o755)
            (root / "tap/.git").mkdir(parents=True)
            git = root / "git"
            git.write_text("""#!/bin/bash
case "$3" in
  branch) echo main ;;
  status) exit 0 ;;
  pull) [[ "$CASE" != offline ]] ;;
  *) exit 2 ;;
esac
""")
            git.chmod(0o755)
            script = script.replace("git -C", f"{git} -C")
            script = script.replace("/opt/homebrew/bin/brew", str(brew)).replace("/Applications/Mesh.app", str(root / "Mesh.app"))
            for case, status in (("current", 0), ("offline", 1), ("upgrade_failed", 1),
                                 ("upgrade_maintenance", 10), ("upgrade", 10)):
                (root / "updated").unlink(missing_ok=True)
                calls = root / "calls"
                calls.write_text("")
                proc = subprocess.run(["/bin/bash", "-c", script, "update", str(root / "Mesh.app")],
                                      cwd=root, env=dict(os.environ, CASE=case))
                self.assertEqual(proc.returncode, status)
                upgrades = [line for line in calls.read_text().splitlines() if line.startswith("upgrade ")]
                self.assertEqual(upgrades, ["upgrade --cask ankur1603/tap/ai-inference-mesh"] if case.startswith("upgrade") else [])


if __name__ == "__main__":
    unittest.main()
