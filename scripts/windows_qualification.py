#!/usr/bin/env python3
"""Produce and validate exact-archive Windows qualification receipts."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import zipfile

SCHEMA = "atl.windows-qualification/1"
ROUTES = {
    "fresh": {"W04": "rollout_candidate", "W05": "rollout_candidate",
              "W09": "rollout_candidate", "W10": "rollout_candidate"},
    "dedicated": {"W06": "fixture", "W07": "rollout_candidate", "W08": "rollout_candidate",
                  "W10": "rollout_candidate", "W11": "fixture",
                  "W12": "rollout_candidate", "W13": "rollout_candidate", "W14": "fixture"},
    "existing": {"W06": "fixture", "W07": "rollout_candidate", "W08": "rollout_candidate",
                 "W10": "rollout_candidate", "W11": "fixture",
                 "W12": "rollout_candidate", "W13": "rollout_candidate", "W14": "fixture"},
}
LAUNCHER_TESTS = {
    "W02": {"TestSetupArgumentsAndSavedSelection", "TestDedicatedRecommendedBeforeProbingAlternatives"},
    "W03": {"TestSetupArgumentsAndSavedSelection", "TestSetupReceiptRefusesOverwrite",
            "TestUnattendedMissingPrerequisiteDoesNotChangeSelection"},
}
LAUNCHER_RUNNERS = {"windows-2025"}
JOBS = {"launcher", "wsl2-host", "package-build", "wsl2-current-install", "wsl2-fresh-candidate"}
DETERMINISTIC_JOBS = {"launcher", "wsl2-host", "pinned-buildkit-worker", "deterministic-package",
                      "deterministic-windows-archive-check", "deterministic-wsl-current", "deterministic-wsl-fresh"}
ROUTE_JOBS = {
    "dedicated": "deterministic-wsl-current (dedicated)",
    "existing": "deterministic-wsl-current (existing)",
    "fresh": "deterministic-wsl-fresh",
}
EVIDENCE_JOBS = {
    **{f"atl-v11-windows-diagnostics-{route}": job for route, job in ROUTE_JOBS.items()},
    **{f"wsl2-diagnostics-launcher-{runner}": f"launcher ({runner})" for runner in LAUNCHER_RUNNERS},
}
RUN_JOBS = (DETERMINISTIC_JOBS - {"launcher", "deterministic-wsl-current"}) | set(EVIDENCE_JOBS.values())
PACKAGE_JOB = "deterministic-package"
PACKAGE_ARTIFACTS = {"artifact_id": "atl-v11-windows-candidate",
                     "fixtures_artifact_id": "atl-v11-windows-current-schema-fixtures",
                     "test_only_artifact_id": "atl-v11-windows-test-only"}


def file_digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def archive_identity(path):
    with zipfile.ZipFile(path) as archive:
        name, = [n for n in archive.namelist() if n.count("/") == 1 and n.endswith("/MANIFEST.json")]
        body = archive.read(name)
    manifest = json.loads(body)
    return {
        "filename": path.name, "zip_sha256": file_digest(path),
        "manifest_sha256": hashlib.sha256(body).hexdigest(),
        "commit": manifest["source"]["commit"], "target": manifest["target"],
        "version": manifest["version"], "kind": manifest["kind"],
        "disposition": manifest["safety_disposition"],
    }


def run_identity():
    return {"repository": os.environ["GITHUB_REPOSITORY"], "workflow": os.environ["GITHUB_WORKFLOW"],
            "run_id": os.environ["GITHUB_RUN_ID"], "run_attempt": os.environ["GITHUB_RUN_ATTEMPT"]}


def identity(candidate, fixtures, deterministic=False, test_only=None):
    result = archive_identity(candidate)
    if (result["target"], result["kind"], result["disposition"]) != (
        "windows-amd64", "candidate", "safety_rollout_candidate"
    ) or result["commit"] != os.environ["GITHUB_SHA"]:
        raise ValueError("build output is not the normal Windows rollout candidate")
    if fixtures is None:
        require(deterministic, "expected three distinct fixture manifests")
        return {"candidate": result, "fixtures": [], "build": run_identity(), "qualification": "deterministic"}
    variants = [archive_identity(path) for path in sorted(fixtures.glob("variant-*/*.zip"))]
    if len(variants) != 3 or len({v["manifest_sha256"] for v in variants}) != 3:
        raise ValueError("expected three distinct fixture manifests")
    if any((v["kind"], v["disposition"]) != ("dev", "safety_rollout_candidate") or
           any(v[key] != result[key] for key in ("commit", "target", "version"))
           for v in variants):
        raise ValueError("fixture provenance differs from the expected source and kind")
    build = {"candidate": result, "fixtures": variants, "build": run_identity()}
    if test_only is not None:
        refusal = archive_identity(test_only)
        if (refusal["kind"], refusal["disposition"]) != ("dev", "safety_test_only") or any(
            refusal[key] != result[key] for key in ("commit", "target", "version")
        ):
            raise ValueError("unexpected fresh refusal fixture identity")
        build["test_only"] = refusal
    if deterministic:
        build["qualification"] = "deterministic"
    return build


def expected_build():
    result = json.loads(os.environ["ATL_QUALIFICATION_BUILD"])
    for key, env in (("artifact_id", "ATL_QUALIFICATION_ARTIFACT"),
                     ("fixtures_artifact_id", "ATL_QUALIFICATION_FIXTURES_ARTIFACT"),
                     ("test_only_artifact_id", "ATL_QUALIFICATION_TEST_ONLY_ARTIFACT")):
        if key != "artifact_id" and "test_only" not in result:
            continue
        artifact = os.environ[env]
        require(artifact.isdigit() and int(artifact) > 0, f"invalid artifact ID for {key}")
        result["build"][key] = artifact
    return result


def compare_downloads(build, candidate, fixtures, test_only=None):
    if archive_identity(candidate) != build["candidate"]:
        raise ValueError("downloaded ZIP or manifest differs from the uploaded candidate")
    if test_only is not None and archive_identity(test_only) != build.get("test_only"):
        raise ValueError("downloaded fresh refusal fixture differs from its verified build")
    if fixtures is not None:
        variants = [archive_identity(path) for path in sorted(fixtures.glob("variant-*/*.zip"))]
        if variants != build["fixtures"]:
            raise ValueError("downloaded fixture identity differs from its verified build")


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def route_scenarios(route, build):
    if build.get("qualification") != "deterministic":
        return ROUTES[route]
    if route == "fresh":
        return {"W04": "rollout_candidate", "W05": "rollout_candidate", "W10": "rollout_candidate",
                "D01": "rollout_candidate", "D02": "rollout_candidate"}
    return {**ROUTES[route], "D01": "rollout_candidate", "D02": "rollout_candidate"}


def route_receipt(route, evidence, build, candidate, fixtures, test_only=None):
    observed = read_json(evidence / "result.json")
    status = observed["status"]
    if observed["route"] != route or observed["commit"] != build["candidate"]["commit"]:
        raise ValueError("route result belongs to a different check")
    if status == "pass":
        if build.get("qualification") == "deterministic":
            require(test_only is not None if route == "fresh" else fixtures is not None,
                    f"{route}: missing route fixtures")
        compare_downloads(build, candidate, fixtures, test_only)
    scenarios = route_scenarios(route, build)
    log = evidence / "lifecycle.txt"
    observed_checks = re.findall(r"ATL_WINDOWS_CHECK ([WD]\d\d)\s*$", log.read_text(encoding="utf-8-sig"), re.M) if log.exists() else []
    if status == "pass" and sorted(observed_checks) != sorted(scenarios):
        raise ValueError("required scenario assertions did not all report passing")
    return {
        "schema": SCHEMA, "route": route, "status": status, **build,
        "acceptance": {**run_identity(), "job": os.environ["GITHUB_JOB"]},
        "target": read_json(evidence / "target.json") if (evidence / "target.json").exists() else {},
        "host": read_json(evidence / "host.json") if (evidence / "host.json").exists() else {},
        "checks": [
            {"id": key, "subject": subject,
             "status": "pass" if key in observed_checks else "not_run",
             "evidence": ["lifecycle.txt", "activation.json"],
             "manifests": [build["candidate"]["manifest_sha256"]] if subject == "rollout_candidate"
             else [v["manifest_sha256"] for v in build["fixtures"]]}
            for key, subject in scenarios.items()
        ],
    }


def require(condition, message):
    if not condition:
        raise ValueError(message)


def validate(routes, build, acceptance, results):
    deterministic = build.get("qualification") == "deterministic"
    require(set(results) == (DETERMINISTIC_JOBS if deterministic else JOBS), "required job list differs")
    require(all(result == "success" for result in results.values()), "a required job failed, skipped or was cancelled")
    require(set(routes) == set(ROUTES), "missing or extra route evidence")
    require(build["candidate"]["commit"] == os.environ["GITHUB_SHA"], "wrong candidate commit")
    for route, receipt in routes.items():
        require(receipt["schema"] == SCHEMA and receipt["route"] == route and receipt["status"] == "pass",
                f"{route}: route failed, skipped or has the wrong identity")
        require(all(receipt[key] == value for key, value in build.items()),
                f"{route}: archive, manifest, target or build provenance differs")
        if deterministic:
            job = "deterministic-wsl-fresh" if route == "fresh" else "deterministic-wsl-current"
        else:
            job = "wsl2-fresh-candidate" if route == "fresh" else "wsl2-current-install"
        observed = receipt["acceptance"]
        require(valid_attempt(observed, {**acceptance, "job": job}),
                f"{route}: stale or unrelated acceptance receipt")
        host, target = receipt["host"], receipt["target"]
        require("Server 2025" in host["caption"] and host["architecture"] == "AMD64" and
                host["build"].isdigit() and re.match(r"^\d+\.\d+", host["wsl_version"]) and
                "wsl2" in target["kernel"].lower() and
                all(target[key] for key in ("distro", "docker", "compose")) and
                re.fullmatch(r"[0-9a-f]{64}", target["engine_sha256"]), f"{route}: incomplete observed host identity")
        scenarios = route_scenarios(route, build)
        require(len(receipt["checks"]) == len(scenarios), f"{route}: missing or duplicate checks")
        checks = {check["id"]: check for check in receipt["checks"]}
        require(set(checks) == set(scenarios), f"{route}: unexpected check IDs")
        for key, subject in scenarios.items():
            check = checks[key]
            manifests = [build["candidate"]["manifest_sha256"]] if subject == "rollout_candidate" else [
                v["manifest_sha256"] for v in build["fixtures"]]
            require(check["status"] == "pass" and check["subject"] == subject and
                    check["evidence"] and check["manifests"] == manifests,
                    f"{route}/{key}: missing passing evidence for the exact subject")



def launcher_receipt(runner, transcript):
    passed = set()
    for line in transcript.read_text(encoding="utf-8-sig").splitlines():
        if line.startswith("{"):
            event = json.loads(line)
            if event.get("Action") == "pass" and event.get("Test"):
                passed.add(event["Test"])
    checks = {}
    for check, tests in LAUNCHER_TESTS.items():
        require(tests <= passed, f"{runner}: required launcher scenarios did not pass")
        checks[check] = sorted(tests)
    return {"schema": SCHEMA, "runner": runner, "acceptance": run_identity(),
            "commit": os.environ["GITHUB_SHA"], "checks": checks}


def valid_attempt(observed, acceptance):
    if not isinstance(observed.get("run_attempt"), str) or not observed["run_attempt"].isdigit():
        return False
    return (0 < int(observed["run_attempt"]) <= int(acceptance["run_attempt"]) and
            observed == {**acceptance, "run_attempt": observed["run_attempt"]})


def validate_launcher(runner, receipt, acceptance):
    require(receipt["schema"] == SCHEMA and receipt["runner"] == runner and
            receipt["commit"] == os.environ["GITHUB_SHA"] and valid_attempt(receipt["acceptance"], acceptance) and
            receipt["checks"] == {key: sorted(tests) for key, tests in LAUNCHER_TESTS.items()},
            f"{runner}: launcher test evidence is missing, stale or incomplete")


def select_run_jobs(acceptance, attempt_jobs, names):
    """Find the most recent actual execution of each required job in this run."""
    jobs = {}
    for attempt, entries in attempt_jobs:
        seen = set()
        for job in entries:
            name = job["name"]
            if name not in names:
                continue
            require(name not in seen and str(job["run_attempt"]) == attempt and
                    str(job["run_id"]) == acceptance["run_id"] and
                    job["workflow_name"] == acceptance["workflow"] and
                    job["head_sha"] == os.environ["GITHUB_SHA"], f"{name}: inconsistent GitHub job history")
            seen.add(name)
            jobs.setdefault(name, job)
        if set(jobs) == names:
            break
    require(set(jobs) == names, f"missing required jobs: {', '.join(sorted(names - set(jobs)))}")
    return jobs


def select_evidence(acceptance, jobs, artifacts, build):
    for name, job in jobs.items():
        require(job["status"] == "completed" and job["conclusion"] == "success",
                f"{name}: attempt {job['run_attempt']} has status {job['status']}/{job['conclusion']}")
    package_attempt = str(jobs[PACKAGE_JOB]["run_attempt"])
    require(valid_attempt({key: build["build"][key] for key in acceptance}, acceptance)
            and build["build"]["run_attempt"] == package_attempt, "wrong package build attempt")

    def artifact_from_job(prefix, job):
        name = f"{prefix}-{job['run_attempt']}"
        matches = [artifact for artifact in artifacts if artifact["name"] == name]
        require(len(matches) == 1 and not matches[0]["expired"], f"{name}: missing, duplicate or expired artifact")
        artifact = matches[0]
        require(str(artifact["workflow_run"]["id"]) == acceptance["run_id"]
                and artifact["workflow_run"]["head_sha"] == os.environ["GITHUB_SHA"]
                and job["started_at"] <= artifact["created_at"] <= job["completed_at"],
                f"{name}: artifact does not belong to that job execution")
        return name, str(artifact["id"])

    for key, prefix in PACKAGE_ARTIFACTS.items():
        name, artifact_id = artifact_from_job(prefix, jobs[PACKAGE_JOB])
        require(build["build"][key] == artifact_id, f"{name}: replaced package artifact")

    evidence = {}
    for prefix, name in EVIDENCE_JOBS.items():
        artifact, artifact_id = artifact_from_job(prefix, jobs[name])
        require(int(jobs[name]["run_attempt"]) >= int(package_attempt), f"{name}: predates the current build")
        evidence[prefix] = {"name": artifact, "artifact_id": artifact_id, "attempt": str(jobs[name]["run_attempt"]),
                            "job_id": jobs[name]["id"]}
    require(len({entry["artifact_id"] for entry in evidence.values()}) == len(evidence), "duplicate evidence IDs")
    return evidence


def github_api(endpoint, field=None):
    args = ["gh", "api", endpoint]
    if field is None:
        return json.loads(subprocess.check_output(args))
    pages = json.loads(subprocess.check_output(args + ["--paginate", "--slurp"]))
    return [entry for page in pages for entry in page[field]]


def select_live_evidence(build, acceptance):
    require(build["qualification"] == "deterministic" and len(build["fixtures"]) == 3 and "test_only" in build,
            "full qualification requires every package fixture")
    endpoint = f"repos/{acceptance['repository']}/actions/runs/{acceptance['run_id']}"
    run = github_api(endpoint)
    require(str(run["id"]) == acceptance["run_id"] and run["name"] == acceptance["workflow"]
            and run["head_sha"] == os.environ["GITHUB_SHA"] and run["head_branch"] == "devel"
            and run["repository"]["full_name"] == acceptance["repository"]
            and run["path"] == ".github/workflows/windows-host.yml"
            and str(run["run_attempt"]) == acceptance["run_attempt"], "wrong Windows workflow run")
    attempts = ((str(number), github_api(f"{endpoint}/attempts/{number}/jobs?per_page=100", "jobs"))
                for number in range(int(acceptance["run_attempt"]), 0, -1))
    jobs = select_run_jobs(acceptance, attempts, RUN_JOBS)
    artifacts = github_api(f"{endpoint}/artifacts?per_page=100", "artifacts")
    return select_evidence(acceptance, jobs, artifacts, build)


def evidence_file(directory, prefix, filename, selected):
    entry = selected[prefix]
    return directory / entry["name"] / filename, entry["attempt"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    for command in ("build", "compare", "route"):
        cmd = sub.add_parser(command)
        cmd.add_argument("candidate", type=Path)
        cmd.add_argument("--fixtures", type=Path)
        cmd.add_argument("--test-only", type=Path)
        if command == "build":
            cmd.add_argument("--deterministic", action="store_true")
        if command == "route":
            cmd.add_argument("route", choices=sorted(ROUTES))
            cmd.add_argument("evidence", type=Path)
    launcher = sub.add_parser("launcher")
    launcher.add_argument("runner", choices=sorted(LAUNCHER_RUNNERS))
    launcher.add_argument("transcript", type=Path)
    launcher.add_argument("output", type=Path)
    selection = sub.add_parser("select-evidence")
    selection.add_argument("output", type=Path)
    combined = sub.add_parser("aggregate")
    combined.add_argument("selection", type=Path)
    combined.add_argument("receipts", type=Path)
    combined.add_argument("output", type=Path)
    args = parser.parse_args()
    if args.command == "build":
        print(json.dumps(identity(args.candidate, args.fixtures, args.deterministic, args.test_only), separators=(",", ":")))
    elif args.command == "compare":
        compare_downloads(expected_build(), args.candidate, args.fixtures, args.test_only)
    elif args.command == "route":
        receipt = route_receipt(args.route, args.evidence, expected_build(), args.candidate, args.fixtures, args.test_only)
        write_json(args.evidence / "qualification.json", receipt)
    elif args.command == "launcher":
        write_json(args.output, launcher_receipt(args.runner, args.transcript))
    elif args.command == "select-evidence":
        try:
            selected = select_live_evidence(expected_build(), run_identity())
        except (KeyError, OSError, ValueError, subprocess.CalledProcessError) as err:
            write_json(args.output, {"error": str(err)})
            raise
        write_json(args.output, selected)
        print(",".join(entry["artifact_id"] for entry in selected.values()))
    else:
        output = {"schema": SCHEMA, "status": "fail", "acceptance": run_identity(), "routes": {}}
        try:
            build = expected_build()
            output.update(build)
            selected = read_json(args.selection)
            require("error" not in selected, selected.get("error"))
            require(set(selected) == set(EVIDENCE_JOBS), "incomplete GitHub evidence selection")
            output["selection"] = selected
            # Selection already checked all effective job outcomes, separately for each matrix leg.
            jobs = dict.fromkeys(DETERMINISTIC_JOBS, "success")
            output["jobs"] = jobs
            for route in ROUTES:
                path, observed_attempt = evidence_file(args.receipts, f"atl-v11-windows-diagnostics-{route}",
                                                       "qualification.json", selected)
                receipt = read_json(path)
                require(receipt["acceptance"]["run_attempt"] == observed_attempt, f"{route}: receipt attempt differs from artifact name")
                for check in receipt["checks"]:
                    for reference in check["evidence"]:
                        require(Path(reference).name == reference and (path.parent / reference).is_file(),
                                f"{route}: missing evidence attachment")
                output["routes"][route] = receipt
            validate(output["routes"], build, output["acceptance"], jobs)
            output["launcher"] = {}
            for runner in sorted(LAUNCHER_RUNNERS):
                path, observed_attempt = evidence_file(args.receipts, f"wsl2-diagnostics-launcher-{runner}",
                                                       "launcher.json", selected)
                receipt = read_json(path)
                require(receipt["acceptance"]["run_attempt"] == observed_attempt, f"{runner}: launcher receipt attempt differs")
                validate_launcher(runner, receipt, output["acceptance"])
                output["launcher"][runner] = receipt
            output["status"] = "pass"
        except (KeyError, ValueError, OSError) as err:
            output["reason"] = str(err)
            raise
        finally:
            write_json(args.output, output)


if __name__ == "__main__":
    main()
