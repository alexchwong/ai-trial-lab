import copy
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
import zipfile
from contextlib import redirect_stdout
from unittest.mock import patch

from windows_qualification import (
    DETERMINISTIC_JOBS, EVIDENCE_JOBS, JOBS, PACKAGE_ARTIFACTS, ROUTE_JOBS, ROUTES,
    RUN_JOBS, SCHEMA, AGGREGATE_JOB, WORKFLOW_NAME, WORKFLOW_PATH, LAUNCHER_TESTS,
    archive_identity, release_candidate, route_scenarios, select_evidence, select_run_jobs, validate,
)


class QualificationReceiptTest(unittest.TestCase):
    def setUp(self):
        self.build = {
            "candidate": {"commit": "a" * 40, "zip_sha256": "b" * 64,
                          "manifest_sha256": "c" * 64, "target": "windows-amd64"},
            "fixtures": [{"manifest_sha256": str(i) * 64} for i in range(1, 4)],
            "build": {"artifact_id": "111", "run_id": "123", "run_attempt": "1"},
        }
        self.acceptance = {"repository": "owner/repo", "workflow": "qualification", "run_id": "124", "run_attempt": "2"}
        self.jobs = dict.fromkeys(JOBS, "success")
        self.routes = {}
        for route, checks in ROUTES.items():
            self.routes[route] = {
                **copy.deepcopy(self.build), "schema": SCHEMA, "route": route, "status": "pass",
                "acceptance": {**self.acceptance, "job": "wsl2-fresh-candidate" if route == "fresh" else "wsl2-current-install"},
                "target": {"kernel": "microsoft-WSL2", "engine_sha256": "e" * 64, "docker": "28",
                           "compose": "2.30", "distro": "Ubuntu 24.04"},
                "host": {"caption": "Windows Server 2025 Datacenter", "architecture": "AMD64",
                         "build": "26100", "wsl_version": "3.0.5"},
                "checks": [{"id": name, "subject": subject, "status": "pass", "evidence": ["check.txt"],
                            "manifests": ["c" * 64] if subject == "rollout_candidate" else
                            [variant["manifest_sha256"] for variant in self.build["fixtures"]]}
                           for name, subject in checks.items()],
            }
        environment = patch.dict(os.environ, GITHUB_SHA=self.build["candidate"]["commit"])
        environment.start()
        self.addCleanup(environment.stop)

    def test_complete(self):
        validate(self.routes, self.build, self.acceptance, self.jobs)

    def test_reuse_exact_build_and_prior_same_run_receipts_on_retry(self):
        self.routes["existing"]["acceptance"]["run_attempt"] = "1"
        validate(self.routes, self.build, self.acceptance, self.jobs)

    def test_missing_and_unsuccessful_jobs(self):
        for status in ("failure", "cancelled", "skipped", None):
            with self.subTest(status=status):
                jobs = dict(self.jobs)
                if status is None:
                    del jobs["launcher"]
                else:
                    jobs["launcher"] = status
                with self.assertRaises(ValueError):
                    validate(self.routes, self.build, self.acceptance, jobs)

    def test_deterministic_qualification_requires_model_free_route_evidence(self):
        build = {**self.build, "qualification": "deterministic"}
        routes = copy.deepcopy(self.routes)
        jobs = dict.fromkeys(DETERMINISTIC_JOBS, "success")
        for route, receipt in routes.items():
            receipt["qualification"] = "deterministic"
            receipt["acceptance"]["job"] = "deterministic-wsl-fresh" if route == "fresh" else "deterministic-wsl-current"
            checks = {entry["id"]: entry for entry in receipt["checks"]}
            for check_id in ("D01", "D02"):
                checks[check_id] = {"id": check_id, "subject": "rollout_candidate", "status": "pass",
                                    "evidence": ["check.txt"], "manifests": ["c" * 64]}
            receipt["checks"] = [checks[check_id] for check_id in route_scenarios(route, build)]
        validate(routes, build, self.acceptance, jobs)
        self.assertNotIn("W09", {check["id"] for check in routes["fresh"]["checks"]})
        for job in ("deterministic-wsl-current", "deterministic-wsl-fresh", "deterministic-windows-archive-check"):
            with self.subTest(job=job), self.assertRaises(ValueError):
                validate(routes, build, self.acceptance, {**jobs, job: "skipped"})
        with self.assertRaises(ValueError):
            validate(routes, build, self.acceptance, self.jobs)
        routes["fresh"]["checks"] = [check for check in routes["fresh"]["checks"] if check["id"] != "D02"]
        with self.assertRaises(ValueError):
            validate(routes, build, self.acceptance, jobs)

    def test_candidate_identity_mismatch(self):
        for key in ("zip_sha256", "manifest_sha256", "commit", "target"):
            with self.subTest(key=key):
                routes = copy.deepcopy(self.routes)
                routes["existing"]["candidate"][key] = "different"
                with self.assertRaises(ValueError):
                    validate(routes, self.build, self.acceptance, self.jobs)

    def test_stale_missing_and_fixture_substitution(self):
        for change in ("stale", "missing", "failed", "substitute"):
            with self.subTest(change=change):
                routes = copy.deepcopy(self.routes)
                if change == "stale":
                    routes["fresh"]["acceptance"]["run_id"] = "123"
                elif change == "missing":
                    routes["fresh"]["checks"].pop()
                elif change == "failed":
                    routes["fresh"]["checks"][0]["status"] = "blocked"
                else:
                    routes["fresh"]["checks"][0]["subject"] = "fixture"
                    routes["fresh"]["checks"][0]["manifests"] = ["1" * 64]
                with self.assertRaises(ValueError):
                    validate(routes, self.build, self.acceptance, self.jobs)


class RetryEvidenceTest(unittest.TestCase):
    def setUp(self):
        self.commit = "a" * 40
        environment = patch.dict(os.environ, GITHUB_SHA=self.commit)
        environment.start()
        self.addCleanup(environment.stop)
        self.run = {"repository": "owner/repo", "workflow": "qualification", "run_id": "124", "run_attempt": "2"}
        self.first_attempt = {
            name: {"id": index, "name": name, "run_attempt": 1, "run_id": 124, "head_sha": self.commit,
                   "status": "completed", "conclusion": "success", "workflow_name": self.run["workflow"],
                   "started_at": "2026-12-01T08:00:00Z", "completed_at": "2026-12-01T09:00:00Z"}
            for index, name in enumerate(sorted(RUN_JOBS), start=1)
        }
        self.existing = ROUTE_JOBS["existing"]
        self.second_attempt = {**self.first_attempt[self.existing], "id": 100, "run_attempt": 2}
        self.build = {"build": {**self.run, "run_attempt": "1"}}
        self.artifacts = []
        for key, prefix in PACKAGE_ARTIFACTS.items():
            self.build["build"][key] = str(self.add_artifact(f"{prefix}-1"))
        for prefix in EVIDENCE_JOBS:
            self.add_artifact(f"{prefix}-1")
        self.add_artifact("atl-v11-windows-diagnostics-existing-2")

    def add_artifact(self, name):
        artifact_id = len(self.artifacts) + 1
        self.artifacts.append({"name": name, "id": artifact_id, "expired": False,
                               "workflow_run": {"id": 124, "head_sha": self.commit},
                               "created_at": "2026-12-01T08:05:00Z"})
        return artifact_id

    def select(self):
        jobs = select_run_jobs(self.run, [("2", [self.second_attempt]), ("1", self.first_attempt.values())], RUN_JOBS)
        return select_evidence(self.run, jobs, self.artifacts, self.build)

    def test_retry_uses_old_build_and_only_retried_route_gets_new_receipt(self):
        selected = self.select()
        self.assertEqual(selected["atl-v11-windows-diagnostics-existing"]["attempt"], "2")
        self.assertEqual(selected["atl-v11-windows-diagnostics-existing"]["job_id"], 100)
        self.assertEqual(selected["atl-v11-windows-diagnostics-dedicated"]["attempt"], "1")
        self.assertEqual(selected["atl-v11-windows-diagnostics-fresh"]["attempt"], "1")

    def test_refuses_newer_failed_cancelled_or_unfinished_job(self):
        for status, conclusion in (("completed", "failure"), ("completed", "cancelled"),
                                   ("completed", "skipped"), ("in_progress", None)):
            with self.subTest(status=status, conclusion=conclusion), self.assertRaisesRegex(ValueError, "attempt 2"):
                self.second_attempt.update(status=status, conclusion=conclusion)
                self.select()

    def test_refuses_old_receipt_when_latest_run_did_not_upload_one(self):
        self.artifacts.pop()
        self.add_artifact("atl-wsl-railpack-diagnostic-2")
        with self.assertRaisesRegex(ValueError, "diagnostics-existing-2: missing"):
            self.select()

    def test_refuses_duplicate_expired_foreign_and_replaced_artifacts(self):
        original = copy.deepcopy(self.artifacts)
        for defect in ("duplicate", "expired", "foreign", "replaced", "outside_job"):
            with self.subTest(defect=defect), self.assertRaises(ValueError):
                self.artifacts = copy.deepcopy(original)
                if defect == "duplicate":
                    self.add_artifact(self.artifacts[-1]["name"])
                elif defect == "expired":
                    self.artifacts[-1]["expired"] = True
                elif defect == "foreign":
                    self.artifacts[-1]["workflow_run"]["id"] = 123
                elif defect == "outside_job":
                    self.artifacts[-1]["created_at"] = "2026-11-29T08:05:00Z"
                else:
                    self.artifacts[0]["id"] = 500
                self.select()

    def test_refuses_old_route_when_package_was_rebuilt(self):
        package = self.first_attempt["deterministic-package"]
        package["run_attempt"] = 2
        self.build["build"]["run_attempt"] = "2"
        for key, prefix in PACKAGE_ARTIFACTS.items():
            self.build["build"][key] = str(self.add_artifact(f"{prefix}-2"))
        with self.assertRaisesRegex(ValueError, "predates the current build"):
            select_evidence(self.run, self.first_attempt, self.artifacts, self.build)


    def test_release_promotes_only_exact_bytes_from_current_main_qualification(self):
        self.run["workflow"] = WORKFLOW_NAME
        for job in [*self.first_attempt.values(), self.second_attempt]:
            job["workflow_name"] = WORKFLOW_NAME
        aggregate = {**self.second_attempt, "id": 101, "name": AGGREGATE_JOB}
        receipt_id = str(self.add_artifact("windows-qualification-2"))
        run = {"id": 124, "name": WORKFLOW_NAME, "path": WORKFLOW_PATH, "head_branch": "main",
               "head_sha": self.commit, "repository": {"full_name": "owner/repo"},
               "head_repository": {"full_name": "owner/repo"}, "run_attempt": 2, "event": "push",
               "status": "completed", "conclusion": "success"}

        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            output = root / "release"
            output.mkdir()
            filename = "AI-Trial-Lab-0.1.0-windows-amd64-aaaaaaa.zip"
            original = root / filename
            with zipfile.ZipFile(original, "w") as archive:
                archive.writestr("ATL/MANIFEST.json", json.dumps({
                    "source": {"commit": self.commit}, "target": "windows-amd64", "version": "0.1.0",
                    "kind": "candidate", "safety_disposition": "safety_rollout_candidate",
                }))
            self.build["build"]["workflow"] = WORKFLOW_NAME
            receipt = {
                **self.build, "schema": SCHEMA, "status": "pass", "qualification": "deterministic",
                "test_only": {}, "fixtures": [{"manifest_sha256": str(i) * 64} for i in range(3)],
                "candidate": archive_identity(original),
                "acceptance": self.run, "selection": self.select(),
                "jobs": dict.fromkeys(DETERMINISTIC_JOBS, "success"),
                "launcher": {"windows-2025": {
                    "schema": SCHEMA, "runner": "windows-2025", "commit": self.commit,
                    "acceptance": {**self.run, "run_attempt": "1"},
                    "checks": {key: sorted(tests) for key, tests in LAUNCHER_TESTS.items()},
                }},
                "routes": {},
            }
            build = {key: receipt[key] for key in ("candidate", "fixtures", "build", "test_only", "qualification")}
            for route in ROUTES:
                receipt["routes"][route] = {
                    **build, "schema": SCHEMA, "route": route, "status": "pass",
                    "acceptance": {**self.run, "job": ROUTE_JOBS[route].split(" (")[0],
                                   "run_attempt": "2" if route == "existing" else "1"},
                    "target": {"kernel": "WSL2", "distro": "ailab", "engine_sha256": "e" * 64,
                               "docker": "29", "compose": "2"},
                    "host": {"caption": "Windows Server 2025", "architecture": "AMD64", "build": "26100",
                             "wsl_version": "3.0.5"},
                    "checks": [
                        {"id": key, "subject": subject, "status": "pass", "evidence": ["lifecycle.txt"],
                         "manifests": [receipt["candidate"]["manifest_sha256"]] if subject == "rollout_candidate"
                         else [v["manifest_sha256"] for v in receipt["fixtures"]]}
                        for key, subject in route_scenarios(route, build).items()
                    ],
                }
            endpoint = "repos/owner/repo/actions/runs/124"
            response = {endpoint: run, f"{endpoint}/attempts/2/jobs?per_page=100": [self.second_attempt, aggregate],
                        f"{endpoint}/attempts/1/jobs?per_page=100": list(self.first_attempt.values()),
                        f"{endpoint}/artifacts?per_page=100": self.artifacts}
            package = original.read_bytes()

            def download(repository, artifact_id, member, destination, directory):
                self.assertEqual(repository, "owner/repo")
                if artifact_id == receipt_id:
                    self.assertEqual(member, "qualification.json")
                    destination.write_text(json.dumps(receipt))
                else:
                    self.assertEqual(artifact_id, self.build["build"]["artifact_id"])
                    self.assertEqual(member, filename)
                    destination.write_bytes(package)

            def api(path, field=None):
                return response[path]

            with patch.dict(os.environ, GITHUB_REPOSITORY="owner/repo"), \
                    patch("windows_qualification.github_api", side_effect=api), \
                    patch("windows_qualification.download_member", side_effect=download), redirect_stdout(io.StringIO()):
                release_candidate("124", output)
                target = output / filename
                self.assertEqual(target.read_bytes(), original.read_bytes())
                target.unlink()
                for key, bad, message in (
                    ("head_branch", "devel", "wrong Windows qualification workflow run"),
                    ("status", "in_progress", "qualification run did not pass"),
                    ("conclusion", "failure", "qualification run did not pass"),
                ):
                    with self.subTest(key=key), patch.dict(run, {key: bad}), self.assertRaisesRegex(ValueError, message):
                        release_candidate("124", output)
                with patch.dict(receipt, {"status": "fail"}), self.assertRaisesRegex(ValueError, "passing full qualification"):
                    release_candidate("124", output)
                with patch.dict(self.second_attempt, {"conclusion": "failure"}), self.assertRaisesRegex(ValueError, "attempt 2"):
                    release_candidate("124", output)
                package += b"different ZIP bytes"
                with self.assertRaisesRegex(ValueError, "ZIP or manifest differs"):
                    release_candidate("124", output)
                self.assertFalse(list(output.iterdir()))


if __name__ == "__main__":
    unittest.main()
