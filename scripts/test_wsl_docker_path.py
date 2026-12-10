"""Check Windows-drive mount detection without a live WSL instance."""
from pathlib import Path
import runpy
import tempfile
import unittest


resolve = runpy.run_path(str(Path(__file__).resolve().parents[1] / "internal/wsldocker/docker_path.py"))["resolve"]


class DockerPathTest(unittest.TestCase):
    def test_windows_mounts_are_excluded_from_lookup_and_child_path(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            custom = root / "windows drives" / "c"
            drvfs = root / "d"
            guest = root / "linux bin"
            alias = root / "alias"
            for folder in (custom, drvfs, guest):
                folder.mkdir(parents=True)
                binary = folder / "docker"
                binary.touch()
                binary.chmod(0o700)
            alias.symlink_to(custom)
            mountinfo = (
                f"1 0 0:1 / {str(custom).replace(' ', chr(92) + '040')} rw - 9p none rw,aname=drvfs;path=C:\\;uid=1000\n"
                f"2 0 0:2 / {drvfs} rw - drvfs D: rw\n"
            )
            mixed = f"{alias}:{custom}::{drvfs}:relative:{guest}:/usr/bin"
            self.assertEqual(resolve("docker", mixed, mountinfo), (str(guest / "docker"), f"{guest}:/usr/bin"))
            with self.assertRaisesRegex(FileNotFoundError, "selected WSL distribution"):
                resolve(str(alias / "docker"), mixed, mountinfo)
