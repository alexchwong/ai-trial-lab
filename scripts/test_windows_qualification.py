import copy
import os
import unittest
from unittest.mock import patch

from windows_qualification import DETERMINISTIC_JOBS, JOBS, ROUTES, SCHEMA, route_scenarios, validate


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


if __name__ == "__main__":
    unittest.main()
