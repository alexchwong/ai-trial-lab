#!/usr/bin/env python3
"""Verify a built AI Trial Lab installer zip: layout, checksums, manifest and no credentials.

    python3 scripts/check_artifact.py dist/AI-Trial-Lab-1.0.0-linux-amd64-abcdef0.zip [--expect-commit SHA]
"""
from __future__ import annotations

import argparse, hashlib, io, json, re, sys, tarfile, zipfile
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


# GnuTLS 3.8.9 publishes these exact keys as cryptographic self-test vectors
# in lib/crypto-selftests-pk.c. Compare the payload rather than relaxing
# the credential scan for a file, image, certificate type or architecture.
# https://github.com/gnutls/gnutls/blob/3.8.9/lib/crypto-selftests-pk.c
GNUTLS_TEST_KEYS = {
    "24a2416c5abbb67327599619c25906553b849d79cbc413e2a061f12de6718838",
    "6d03bbf47115fad00d6f990593a6465ca693d0f6d797721cfc94b0190349b50d",
    "9ab6db67523ba6071fdb948b3ce38349ec08fb726f359abbbca33a3a84238ba2",
    "bf552d2ff30b20f0b0ee2bcc357a5ab68dbe899ae09a0071b097bee2d2434332",
    "cadf1e62661d5d21a7fce2c80b3319022ee366137e4b302a7ea78b7f17d6f599",
    "f287c70b1db074fe73f73bfb1f09a8b0231e0d951d5bfd30a742bcb9de9195ab",
}
KEY_BODY = re.compile(rb"-----BEGIN ([A-Z ]*PRIVATE KEY)-----\r?\n([A-Za-z0-9+/=\r\n]+?)-----END \1-----")
KEY_PREFIX = re.compile(rb"-----BEGIN [A-Z ]*PRIVATE KEY-----\r?\n[A-Za-z0-9+/=]{12,}")
DEPENDENCY_ARCHIVES = {
    "dependencies/webspell.tar", "dependencies/railpack.tar",
    "linux/dependencies/webspell.tar", "linux/dependencies/railpack.tar",
}


def dependency_content_secret(name, data):
    if any(pattern.search(data) for pattern in SECRET_PATTERNS[:-1]):
        return True
    remaining = data
    if re.fullmatch(r"(?:\./)?usr/lib/(?:aarch64|x86_64)-linux-gnu/libgnutls\.so\.30\.34\.3", name):
        def remove_test_key(match):
            payload = re.sub(rb"\s", b"", match[2])
            return b"" if hashlib.sha256(payload).hexdigest() in GNUTLS_TEST_KEYS else match[0]
        remaining = KEY_BODY.sub(remove_test_key, remaining)
    return KEY_PREFIX.search(remaining) is not None


def check_dependency_archive(name, data):
    problems = []
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as image:
        members = image.getmembers()
        manifest = json.load(image.extractfile("manifest.json"))
        if len(manifest) != 1 or manifest[0].get("RepoTags"):
            raise ValueError("dependency image is not a single tagless archive")
        layers = set(manifest[0]["Layers"])
        if len({m.name for m in members}) != len(members) or not layers <= {m.name for m in members if m.isfile()}:
            raise ValueError("ambiguous or incomplete dependency layer inventory")
        for member in members:
            if not member.isfile():
                continue
            with image.extractfile(member) as contents:
                if member.name not in layers:
                    if any(pattern.search(contents.read()) for pattern in SECRET_PATTERNS):
                        problems.append(f"possible credential in {name}/{member.name}")
                    continue
                with tarfile.open(fileobj=contents, mode="r|*") as layer:
                    for entry in layer:
                        if entry.isfile():
                            if entry.size > 256 << 20:
                                raise ValueError("dependency layer file exceeds the scanning limit")
                            with layer.extractfile(entry) as entry_data:
                                if dependency_content_secret(entry.name, entry_data.read()):
                                    problems.append(f"possible credential in {name}/{entry.name}")
    return problems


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
        if name in DEPENDENCY_ARCHIVES:
            try:
                problems.extend(check_dependency_archive(name, data))
            except (tarfile.TarError, ValueError, KeyError, OSError, TypeError) as exc:
                problems.append(f"invalid dependency archive {name}: {exc}")
            continue
        for pat in SECRET_PATTERNS:
            if pat.search(data):
                problems.append(f"possible credential in {name}")
    _ = other
    return problems


if __name__ == "__main__":
    sys.exit(main())
