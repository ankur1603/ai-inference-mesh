"""Exercise the preview updater against a fake Homebrew without changing installed apps."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class BrewUpdate(unittest.TestCase):
    def test_cask_updates(self):
        self.check_updates("brew-update.sh", "cask", "ai-inference-mesh", "/Applications/Mesh.app")

    def test_formula_updates(self):
        self.check_updates("formula-update.sh", "formula", "mesh-local", "/opt/homebrew/opt/mesh-local/libexec/Mesh.app")

    def check_updates(self, filename, kind, package, installed_app):
        script = Path(__file__).with_name(filename).read_text()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binary = root / "Mesh.app/Contents/MacOS/Mesh"
            binary.parent.mkdir(parents=True)
            binary.touch(mode=0o755)
            brew = root / "brew"
            brew.write_text("""#!/bin/bash
echo "$@" >> calls
case "$1" in
  list) [[ "$4" == "$PACKAGE" ]] || exit 1; if [[ -f updated ]]; then echo 'mesh 2'; else echo 'mesh 1'; fi ;;
  --repository) echo "$PWD/tap" ;;
  outdated) if [[ "$CASE" == upgrade* && ! -f updated ]]; then echo "$PACKAGE"; exit 1; fi ;;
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
            script = script.replace("/opt/homebrew/bin/brew", str(brew)).replace(installed_app, str(root / "Mesh.app"))
            for case, status in (("current", 0), ("offline", 1), ("upgrade_failed", 1),
                                 ("upgrade_maintenance", 10), ("upgrade", 10)):
                (root / "updated").unlink(missing_ok=True)
                calls = root / "calls"
                calls.write_text("")
                proc = subprocess.run(["/bin/bash", "-c", script, "update", str(root / "Mesh.app")],
                                      cwd=root, env=dict(os.environ, CASE=case, PACKAGE=package),
                                      capture_output=True, text=True)
                self.assertEqual(proc.returncode, status)
                upgrades = [line for line in calls.read_text().splitlines() if line.startswith("upgrade ")]
                expected_upgrade = case.startswith("upgrade")
                self.assertEqual(upgrades, [f"upgrade --{kind} ankur1603/tap/{package}"] if expected_upgrade else [])
                self.assertEqual("Mesh: Installing Homebrew update" in proc.stdout, expected_upgrade)


if __name__ == "__main__":
    unittest.main()
