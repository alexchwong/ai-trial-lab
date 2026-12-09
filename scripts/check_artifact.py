#!/usr/bin/env python3
"""Verify a built AI Trial Lab installer zip: layout, checksums, manifest and no credentials.

    python3 scripts/check_artifact.py dist/AI-Trial-Lab-1.0.0-linux-amd64-abcdef0.zip [--expect-commit SHA]
"""
from __future__ import annotations

import argparse, hashlib, json, re, sys, zipfile
from pathlib import Path

REQUIRED = {
    "linux": ["ailab", "Start AI Lab.desktop", "Owner_Guide.md.txt"],
    "windows": ["Start AI Lab.exe", "linux/ailab", "Owner_Guide.md.txt"],
    "darwin": ["Start AI Lab.app/Contents/Info.plist", "Start AI Lab.app/Contents/MacOS/ailab", "Owner_Guide.md.txt"],
}
SECRET_PATTERNS = [
    re.compile(rb"sk-or-v1-[0-9a-f]{20,}"),
    re.compile(rb"sk-ant-[A-Za-z0-9_-]{20,}"),
    re.compile(rb"gh[pousr]_[A-Za-z0-9]{30,}"),
    re.compile(rb"OPENROUTER_API_KEY\s*=\s*['\"]?[A-Za-z0-9-]{16,}"),
    re.compile(rb"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
]


def main(argv=None) -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("zip", type=Path, nargs="+")
    ap.add_argument("--expect-commit")
    lifecycle = ap.add_mutually_exclusive_group()
    lifecycle.add_argument("--lifecycle-candidate-test", action="store_true")
    lifecycle.add_argument("--lifecycle-rollout-candidate", action="store_true")
    args = ap.parse_args(argv)
    bad = 0
    for z in args.zip:
        problems = check(z, args.expect_commit, args.lifecycle_candidate_test, args.lifecycle_rollout_candidate)
        for p in problems:
            print(f"{z.name}: {p}", file=sys.stderr)
        print(f"{z.name}: {'FAIL' if problems else 'ok'}")
        bad += bool(problems)
    return 1 if bad else 0


def check(path: Path, expect_commit: str | None, lifecycle_candidate_test: bool = False,
          lifecycle_rollout_candidate: bool = False) -> list[str]:
    problems: list[str] = []
    m = re.match(r"AI-Trial-Lab-(.+)-(linux|windows|darwin)-(amd64|arm64)-([0-9a-f]{7})\.zip$", path.name)
    if not m:
        return [f"unexpected file name {path.name}"]
    version, osname, arch, short = m.groups()
    top = f"AI-Trial-Lab-{version}-{osname}-{arch}"
    with zipfile.ZipFile(path) as zf:
        names = zf.namelist()
        if {n.split("/", 1)[0] for n in names} != {top}:
            problems.append(f"zip must contain only {top}/")
        files = {n[len(top) + 1:]: zf.read(n) for n in names if not n.endswith("/")}
    for req in REQUIRED[osname] + ["MANIFEST.json", "SHA256SUMS"]:
        if req not in files:
            problems.append(f"missing {req}")
    helpers = [n for n in files if re.search(r"ailab-helper-linux-(amd64|arm64)$", n)]
    if not helpers or any(not n.endswith(arch) for n in helpers):
        problems.append(f"helper binary for linux/{arch} missing or wrong architecture: {helpers}")
    other = {"linux", "windows", "darwin"} - {osname}
    if osname != "windows" and any(n.endswith(".exe") for n in files):
        problems.append("contains Windows binaries")
    if "SHA256SUMS" in files:
        listed = {}
        for line in files["SHA256SUMS"].decode().splitlines():
            digest, name = line.split(None, 1)
            listed[name.strip()] = digest
        for name, data in files.items():
            if name != "SHA256SUMS" and listed.get(name) != hashlib.sha256(data).hexdigest():
                problems.append(f"checksum missing or wrong for {name}")
    if "MANIFEST.json" in files:
        man = json.loads(files["MANIFEST.json"])
        if man.get("version") != version or man.get("target") != f"{osname}-{arch}":
            problems.append("manifest version/target do not match the file name")
        is_lifecycle_candidate = lifecycle_candidate_test or lifecycle_rollout_candidate
        expected_disposition = "safety_rollout_candidate" if is_lifecycle_candidate else "safety_test_only"
        if man.get("safety_disposition") != expected_disposition:
            problems.append(f"manifest must declare {expected_disposition}")
        candidate_kind = "candidate" if lifecycle_rollout_candidate else "dev"
        if is_lifecycle_candidate and (osname not in ("linux", "windows") or man.get("kind") != candidate_kind):
            problems.append(f"lifecycle qualification requires a Linux or Windows {candidate_kind} archive")
        if is_lifecycle_candidate and "atl_test_engine.py" not in files:
            problems.append("missing the packaged disposable-engine verifier")
        commit = man.get("source", {}).get("commit", "")
        if not commit.startswith(short):
            problems.append(f"manifest commit {commit} does not match {short}")
        if expect_commit and commit != expect_commit:
            problems.append(f"manifest commit {commit} != expected {expect_commit}")
        if man.get("source", {}).get("dirty"):
            problems.append("built from a dirty tree")
    for name, data in files.items():
        for pat in SECRET_PATTERNS:
            if pat.search(data):
                problems.append(f"possible credential in {name}")
    _ = other
    return problems


if __name__ == "__main__":
    sys.exit(main())
