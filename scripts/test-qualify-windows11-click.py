#!/usr/bin/env python3
"""Exercise the one-click shell handoff without a Windows host or Docker."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
import zipfile

SCRIPTS = Path(__file__).resolve().parent


class QualificationLaunch(unittest.TestCase):
    def test_automatic_artifact_admission_and_failure_bundle(self):
        for valid in (False, True):
            with self.subTest(valid=valid), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                scripts = root / "scripts"
                scripts.mkdir()
                for name in ("qualify-windows11.sh", "qualify-windows11.ps1",
                             "qualify-windows11-template.ps1", "package-wsl-qualification.py"):
                    shutil.copy(SCRIPTS / name, scripts / name)
                (scripts / "check_artifact.py").write_text(
                    "import os,sys\nfrom pathlib import Path\n"
                    "with Path('verified').open('a') as f: print(sys.argv[1:],file=f)\n"
                    "sys.exit(int(os.environ['REJECT']))\n")
                subprocess.run(["git", "init", "-q"], cwd=root, check=True)
                subprocess.run(["git", "add", "scripts"], cwd=root, check=True)
                subprocess.run(["git", "-c", "user.name=fixture", "-c", "user.email=f@example.org",
                                "commit", "-qm", "fixture"], cwd=root, check=True)
                sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()
                bin_dir = root / "bin"
                bin_dir.mkdir()
                for name, cmd in {
                    "uname": "echo microsoft-fixture-WSL2",
                    "gh": 'echo "$*" >> calls; if [ "$1 $2" = "run list" ]; then echo 123; fi',
                    "powershell.exe": 'echo "$*" > launched',
                    "wslpath": 'echo "$2"',
                    "explorer.exe": 'exit 0',
                }.items():
                    script = bin_dir / name
                    script.write_text("#!/bin/sh\n" + cmd + "\n")
                    script.chmod(0o755)
                result = subprocess.run(["bash", "scripts/qualify-windows11.sh", "--automatic"], cwd=root,
                                        env={**os.environ, "PATH": str(bin_dir) + ":" + os.environ["PATH"],
                                             "REJECT": str(int(not valid))}, capture_output=True)
                self.assertEqual(result.returncode, 0 if valid else 20, result.stderr)
                self.assertEqual((root / "launched").exists(), valid)
                self.assertIn(f"--commit {sha}", (root / "calls").read_text())
                if valid:
                    self.assertIn("-Automatic", (root / "launched").read_text())
                    self.assertEqual(len((root / "verified").read_text().splitlines()), 4)
                bundle, = (root / "dist/windows-qualification").glob("*.zip")
                with zipfile.ZipFile(bundle) as evidence:
                    receipt = json.loads(evidence.read("qualification.json"))
                self.assertEqual(receipt["commit"], sha)
                self.assertEqual(receipt["stage"], "completed" if valid else "download-exact-ci-artifacts")
                self.assertEqual(receipt["exit_code"] == 0, valid)


if __name__ == "__main__":
    unittest.main()
