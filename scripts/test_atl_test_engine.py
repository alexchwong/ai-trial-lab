import json
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import patch

from atl_test_engine import Refused, preflight


class DisposableEngineTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name).resolve()
        self.root = self.base / "lab"
        self.root.mkdir(mode=0o700)
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.bind(str(self.base / "docker.sock"))
        self.addCleanup(self.sock.close)
        self.env = {"ATL_TEST_ENGINE": "disposable", "ATL_TEST_ENGINE_ID": "engine-1",
                    "ATL_TEST_RUN_ID": "a" * 32, "ATL_TEST_ROOT": str(self.root),
                    "DOCKER_HOST": "unix://" + str(self.base / "docker.sock")}
        self.patch = patch("atl_test_engine.tempfile.gettempdir", return_value=str(self.base))
        self.addCleanup(self.patch.stop)
        self.patch.start()
        self.engine = {"ID": "engine-1", "containers": [], "volumes": [], "networks": []}
        docker = patch("atl_test_engine.docker", side_effect=self.docker)
        self.mock = docker.start()
        self.addCleanup(docker.stop)

    def docker(self, env, command, *args):
        self.assertEqual(env["DOCKER_HOST"], self.env["DOCKER_HOST"])
        if command == "info":
            return self.engine["ID"]
        if command == "ps":
            return "\n".join(self.engine["containers"])
        if command == "network":
            return "\n".join(json.dumps(row) for row in self.engine["networks"])
        if command == "image":
            return ""
        if command == "volume" and args[0] == "ls":
            return "\n".join(self.engine["volumes"])
        if command == "volume" and args[0] == "inspect":
            return '{"Name":"atl_lab_owner","CreatedAt":"test","Labels":{}}'
        self.fail(f"unexpected Docker command {command} {args}")

    def test_refuses_implicit_engine_ambiguous_selection_and_bad_root(self):
        for changes in ({"DOCKER_HOST": ""}, {"DOCKER_CONTEXT": "foreign"},
                        {"AILAB_HOME": str(self.base)}, {"ATL_TEST_ENGINE": ""}):
            with self.subTest(changes=changes):
                self.mock.reset_mock()
                with self.assertRaises(Refused):
                    preflight({**self.env, **changes})
                self.mock.assert_not_called()

    def test_refuses_mismatched_engine_and_nonempty_inventory(self):
        with self.assertRaisesRegex(Refused, "engine ID"):
            preflight({**self.env, "ATL_TEST_ENGINE_ID": "wrong"})
        for key, value in (("containers", "foreign-stopped-id"), ("volumes", "atl_lab_owner")):
            with self.subTest(kind=key):
                self.engine[key] = [value]
                with self.assertRaisesRegex(Refused, "pre-existing"):
                    preflight(self.env)
                self.engine[key] = []
        self.assertEqual(list(self.root.iterdir()), [])

    def test_continuation_matches_exact_inventory_and_run(self):
        self.assertEqual(preflight(self.env), self.root)
        self.assertEqual(preflight(self.env, "resume"), self.root)
        self.engine["containers"] = ["foreign-stopped-id"]
        with self.assertRaisesRegex(Refused, "inventory changed"):
            preflight(self.env, "resume")
        self.engine["containers"] = []
        with self.assertRaisesRegex(Refused, "binding"):
            preflight({**self.env, "ATL_TEST_RUN_ID": "b" * 32}, "resume")
        second = self.base / "other-root"
        second.mkdir(mode=0o700)
        with self.assertRaisesRegex(Refused, "already been bound"):
            preflight({**self.env, "ATL_TEST_ROOT": str(second)})

    def test_resume_compares_exact_network_identity_not_formatter_order(self):
        row = {"ID": "first", "Name": "bridge", "Driver": "bridge", "Scope": "local", "Labels": "a=b,c=d"}
        self.engine["networks"] = [row]
        preflight(self.env)
        row["Labels"] = "c=d,a=b"
        self.assertEqual(preflight(self.env, "resume"), self.root)
        row["ID"] = "replacement"
        with self.assertRaisesRegex(Refused, "networks"):
            preflight(self.env, "resume")

    def test_existing_metadata_root_refused_before_engine_inspection(self):
        (self.root / "atl.db").write_bytes(b"fixture")
        with self.assertRaisesRegex(Refused, "root must be empty"):
            preflight(self.env)
        self.mock.assert_not_called()


if __name__ == "__main__":
    unittest.main()
