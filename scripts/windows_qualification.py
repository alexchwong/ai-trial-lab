#!/usr/bin/env python3
"""Produce and validate exact-archive Windows qualification receipts."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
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
    artifact = os.environ["ATL_QUALIFICATION_ARTIFACT"]
    if not artifact.isdigit() or int(artifact) <= 0:
        raise ValueError("normal candidate artifact has no upload identity")
    result["build"]["artifact_id"] = artifact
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
    return {**ROUTES[route], "D01": "rollout_candidate"}


def route_receipt(route, evidence, build, candidate, fixtures):
    observed = read_json(evidence / "result.json")
    status = observed["status"]
    if observed["route"] != route or observed["commit"] != build["candidate"]["commit"]:
        raise ValueError("route result belongs to a different check")
    if status == "pass":
        compare_downloads(build, candidate, fixtures)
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


def latest_transcript(directory, name, filename, attempt, prefix="wsl2-diagnostics"):
    for number in range(int(attempt), 0, -1):
        folder = directory / f"{prefix}-{name}-{number}"
        if folder.is_dir():
            # A newer incomplete or failed receipt cannot be replaced by an older pass.
            return folder / filename, str(number)
    raise ValueError(f"missing latest required receipt for {name}")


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
    combined = sub.add_parser("aggregate")
    combined.add_argument("receipts", type=Path)
    combined.add_argument("output", type=Path)
    args = parser.parse_args()
    if args.command == "build":
        print(json.dumps(identity(args.candidate, args.fixtures, args.deterministic, args.test_only), separators=(",", ":")))
    elif args.command == "compare":
        compare_downloads(expected_build(), args.candidate, args.fixtures, args.test_only)
    elif args.command == "route":
        receipt = route_receipt(args.route, args.evidence, expected_build(), args.candidate, args.fixtures)
        write_json(args.evidence / "qualification.json", receipt)
    elif args.command == "launcher":
        write_json(args.output, launcher_receipt(args.runner, args.transcript))
    else:
        output = {"schema": SCHEMA, "status": "fail", "acceptance": run_identity(), "routes": {}}
        try:
            build = expected_build()
            output.update(build)
            jobs = json.loads(os.environ["ATL_QUALIFICATION_JOBS"])
            output["jobs"] = jobs
            attempt = output["acceptance"]["run_attempt"]
            prefix = "atl-v11-windows-diagnostics" if build.get("qualification") == "deterministic" else "wsl2-diagnostics"
            for route in ROUTES:
                path, observed_attempt = latest_transcript(args.receipts, route, "qualification.json", attempt, prefix)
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
                path, observed_attempt = latest_transcript(args.receipts, f"launcher-{runner}", "launcher.json", attempt)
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
