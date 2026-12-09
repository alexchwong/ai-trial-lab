#!/usr/bin/env python3
"""Portable regressions for the Windows qualification and WSL journal."""
import hashlib
import json
import os
from pathlib import Path
import runpy
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
activation = runpy.run_path(str(ROOT / "cmd/ailab-win/activate.py"))
activate = activation["activate"]
module = activate.__globals__
redact = runpy.run_path(str(ROOT / "scripts/package-wsl-qualification.py"))["redact"]


class GenerationRecovery(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.base = self.root / "opt"
        self.state = self.root / "state"
        self.generations = self.base / "generations"
        self.journal = self.state / "update.json"
        self.link = self.base / "current"
        self.paths = {
            "home": temp.name, "overrides": {},
            "metadata_root": temp.name + "/config", "data_root": temp.name + "/data",
            "instance_lock": temp.name + "/config/run/supervisor.lock",
        }
        self.installation = "a" * 32
        self.generations.mkdir(parents=True)
        self.state.mkdir()
        lock = Path(self.paths["instance_lock"])
        lock.parent.mkdir(parents=True)
        lock.touch()

        # Execute the transaction on real temporary files and locks. Only
        # account/privilege checks and the external preflight binary are faked.
        def identity(path):
            info = path.stat()
            return [info.st_dev, info.st_ino]

        patches = patch.dict(module, {
            "STATE": self.state, "BASE": self.base, "GENERATIONS": self.generations,
            "LINK": self.link, "JOURNAL": self.journal, "trusted_dir": lambda path, create=False: None,
            "trusted_file": lambda path, mode: os.open(path, mode, 0o644),
            "directory_id": identity,
        })
        patches.start()
        self.addCleanup(patches.stop)
        for name, value in [
            ("run", None),
            ("check_output", lambda *args, **kwargs: json.dumps({
                **self.paths, "schema": "ailab.preflight/1", "build": {"manifest_sha256": self.current},
            })),
        ]:
            mock = patch.object(module["subprocess"], name)
            fn = mock.start()
            if value is not None:
                fn.side_effect = value
            self.addCleanup(mock.stop)
        self.uid = os.getuid() or 65534
        if os.getuid() == 0:
            os.chown(lock, self.uid, -1)
        self.source = self.root / "source"
        self.current = self.package(self.source, b"current")
        self.active = self.publish(self.current, self.source, "launch_attempted")
        self.previous = self.make_previous("previous")
        self.retired = self.make_previous("retired")
        self.receipt = dict(schema=1, installation=self.installation, active=self.active,
                            previous=self.previous, retired=[self.retired], pending=None)
        self.link.symlink_to("generations/" + self.current)
        module["persist"](self.receipt)

    def package(self, directory, payload):
        binary = directory / "linux/ailab"
        binary.parent.mkdir(parents=True)
        binary.write_bytes(payload)
        fdigest = hashlib.sha256(payload).hexdigest()
        manifest = json.dumps({"files": {"linux/ailab": fdigest}}).encode()
        digest = hashlib.sha256(manifest).hexdigest()
        (directory / "MANIFEST.json").write_bytes(manifest)
        (directory / "SHA256SUMS").write_text(f"{fdigest}  linux/ailab\n{digest}  MANIFEST.json\n")
        return digest

    def publish(self, digest, source, phase):
        target = self.generations / digest
        target.mkdir()
        module["verify_tree"](target, digest, source)
        return dict(digest=digest, attempt=digest[:32], phase=phase, uid=self.uid,
                    identity=module["directory_id"](target),
                    **{k: self.paths[k] for k in ("metadata_root", "instance_lock", "data_root")})

    def make_previous(self, name):
        source = self.root / name
        digest = self.package(source, name.encode())
        return self.publish(digest, source, "ready")

    def run_activation(self):
        return activate(self.source, self.current, self.installation, self.uid, self.paths, None)

    def test_failed_and_successful_repair_preserve_retired_until_readiness(self):
        (self.generations / self.current / "linux/ailab").write_bytes(b"damaged")
        (self.source / "linux/ailab").write_bytes(b"bad replacement")
        with self.assertRaisesRegex(ValueError, "payload differs"):
            self.run_activation()
        older = self.generations / self.retired["digest"]
        self.assertTrue(older.is_dir())
        (self.source / "linux/ailab").write_bytes(b"current")
        result = self.run_activation()
        self.assertEqual(result["phase"], "launch_attempted")
        self.assertNotEqual(result["identity"], self.active["identity"])
        durable = json.loads(self.journal.read_bytes())
        self.assertEqual(durable["damaged"][0]["identity"], self.active["identity"])
        self.assertTrue(older.is_dir())

    def test_first_setup_authority_is_consumed_and_stale_checkpoint_cannot_restore_it(self):
        self.receipt["setup_engine"] = "prepared-engine"
        module["persist"](self.receipt)
        paths = dict(self.paths, setup_engine="prepared-engine")
        ready = dict(digest=self.current, attempt=self.active["attempt"], metadata_root=self.paths["metadata_root"],
                     installation=self.installation, observed="2026-12-09T00:00:00Z", identity="version source " + self.current)
        result = activate(self.source, self.current, self.installation, self.uid, paths, ready)
        self.assertEqual(result["phase"], "ready")
        self.assertNotIn("setup_engine", json.loads(self.journal.read_bytes()))
        restored = activate(self.source, self.current, self.installation, self.uid, paths, None)
        self.assertEqual(restored["attempt"], result["attempt"])
        self.assertNotIn("setup_engine", json.loads(self.journal.read_bytes()))

    def test_repair_refuses_substituted_directory(self):
        target = self.generations / self.current
        target.rename(self.base / "original")
        target.mkdir()
        (target / "MANIFEST.json").write_text("unowned contents")
        with self.assertRaisesRegex(ValueError, "no matching publication identity"):
            self.run_activation()
        self.assertEqual((target / "MANIFEST.json").read_text(), "unowned contents")
        self.assertIsNone(json.loads(self.journal.read_bytes())["pending"])

    def test_journal_overflow_keeps_last_readable_checkpoint(self):
        before = self.journal.read_bytes()
        with self.assertRaisesRegex(ValueError, "journal is full"):
            module["persist"](dict(self.receipt, damaged=["x" * module["JOURNAL_LIMIT"]]))
        self.assertEqual(self.journal.read_bytes(), before)
        self.assertEqual(self.run_activation()["digest"], self.current)

    def test_reopen_reconciles_legacy_copy_from_previous_converter(self):
        executable = b"pre-Part-B executable"
        digest = hashlib.sha256(executable).hexdigest()
        legacy = self.base / "ailab"
        legacy.symlink_to("current/linux/ailab")
        copied = self.base / ("legacy-ailab-" + digest)
        copied.write_bytes(b"different bytes")
        unknown = self.base / ("legacy-ailab-" + "f" * 64)
        unknown.write_bytes(b"foreign file")
        helper = self.base / "ailab-helper-linux-amd64"
        helper.write_bytes(b"legacy helper")
        manifest = self.base / "MANIFEST.json"
        manifest.write_text(json.dumps({"files": {
            "linux/ailab": digest,
            "linux/" + helper.name: hashlib.sha256(helper.read_bytes()).hexdigest(),
        }}))
        fstat = os.fstat
        instance_inode = Path(self.paths["instance_lock"]).stat().st_ino

        def fixture_owner(fd):
            info = fstat(fd)
            if info.st_ino == instance_inode:
                return info
            return SimpleNamespace(st_uid=0, st_mode=info.st_mode, st_nlink=info.st_nlink,
                                   st_dev=info.st_dev, st_ino=info.st_ino)

        before = self.journal.read_bytes()
        with patch.object(os, "fstat", side_effect=fixture_owner):
            with self.assertRaisesRegex(ValueError, "legacy ailab differs"):
                self.run_activation()
            self.assertEqual(self.journal.read_bytes(), before)
            copied.write_bytes(executable)
            inode = copied.stat()
            self.assertEqual(self.run_activation(), self.active)
            durable = json.loads(self.journal.read_bytes())
            self.assertEqual(durable["legacy"]["missing"], [])
            self.assertEqual(set(durable["legacy"]["files"]), {"ailab", helper.name, manifest.name})
            self.assertEqual(durable["legacy"]["files"]["ailab"], {
                "identity": [inode.st_dev, inode.st_ino], "digest": digest,
            })
            self.assertEqual(self.run_activation(), self.active)
            self.assertEqual(json.loads(self.journal.read_bytes()), durable)
        self.assertEqual(copied.stat().st_ino, inode.st_ino)
        self.assertEqual(legacy.readlink(), Path("current/linux/ailab"))
        self.assertEqual(unknown.read_bytes(), b"foreign file")

    def test_flat_inventory_survives_link_interruption(self):
        legacy = self.base / "ailab"
        helper = self.base / "ailab-helper-linux-amd64"
        files = {legacy: b"flat executable", helper: b"flat helper"}
        for path, data in files.items():
            path.write_bytes(data)
        (self.base / "MANIFEST.json").write_text(json.dumps({
            "files": {"linux/" + path.name: hashlib.sha256(data).hexdigest() for path, data in files.items()},
        }))
        fstat = os.fstat

        def fixture_owner(fd):
            info = fstat(fd)
            return SimpleNamespace(st_uid=0, st_mode=info.st_mode, st_nlink=info.st_nlink,
                                   st_dev=info.st_dev, st_ino=info.st_ino)

        with patch.object(os, "fstat", side_effect=fixture_owner):
            module["record_legacy"](self.receipt)
            durable = json.loads(self.journal.read_bytes())
            with patch.object(os, "replace", side_effect=OSError("link cut")):
                with self.assertRaisesRegex(OSError, "link cut"):
                    module["compatibility_link"](durable, self.active)
            module["compatibility_link"](durable, self.active)
        self.assertTrue(legacy.is_symlink())
        self.assertEqual(set(durable["legacy"]["files"]), {legacy.name, helper.name, "MANIFEST.json"})
        self.assertEqual(helper.read_bytes(), files[helper])
        # The same manifest and helper also remain evidence if the old
        # executable had already been lost before conversion.
        legacy.unlink()
        durable.pop("legacy")
        with patch.object(os, "fstat", side_effect=fixture_owner):
            module["record_legacy"](durable)
            module["compatibility_link"](durable, self.active)
        self.assertEqual(durable["legacy"]["missing"], ["ailab"])
        self.assertEqual(set(durable["legacy"]["files"]), {helper.name, "MANIFEST.json"})
        self.assertTrue(legacy.is_symlink())


class DiagnosticBundle(unittest.TestCase):
    def test_raw_and_serialized_profile_paths_are_redacted(self):
        profile = r"C:\Users\ExampleOwner\Temp"
        for evidence in (profile, json.dumps({"path": profile})):
            result = redact(evidence)
            self.assertIn("[user-profile]", result)
            self.assertNotIn("ExampleOwner", result)
        self.assertNotIn("fixture-secret", redact("Authorization: fixture-secret"))


if __name__ == "__main__":
    unittest.main()
