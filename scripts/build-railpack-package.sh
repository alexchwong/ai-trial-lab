#!/usr/bin/env bash
set -euo pipefail
if (( $# != 2 )); then
  echo 'Usage: bash scripts/build-railpack-package.sh <amd64|arm64> <empty-output-directory>' >&2
  exit 2
fi
arch="$1"
out="$2"
case "$arch" in
  amd64) rail=x86_64; mise=x64
    rail_sha=3430e5a918f53b8a55aa3a9ee7f8265c1438947ecc587bc7491397cf1d372a60
    mise_sha=17e3120b67781b93da3d49c0dc62e287f2576e338b32f5d1c3095c9de7d2ba1e ;;
  arm64) rail=arm64; mise=arm64
    rail_sha=caec7d54b001862d87df480fe6b1d27991bc91910c16dfbc4cb4e65179d355ba
    mise_sha=7777120ca0a3fb2f0394122fe25a556b7b84a7b450cd18a340fb825cbd1b99b4 ;;
  *) echo 'Unsupported planner architecture' >&2; exit 2 ;;
esac
root="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$out"
if [ -n "$(ls -A "$out")" ]; then
  echo 'Planner package output directory must be empty' >&2; exit 2
fi
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cp "$root/packaging/railpack/"* "$work/"
curl -fsSL "https://github.com/railwayapp/railpack/releases/download/v0.46.1/railpack-v0.46.1-$rail-unknown-linux-musl.tar.gz" -o "$work/railpack.tar.gz"
curl -fsSL "https://github.com/jdx/mise/releases/download/v2026.12.3/mise-v2026.12.3-linux-$mise-musl.tar.gz" -o "$work/mise.tar.gz"
python3 - "$work" "$rail_sha" "$mise_sha" <<'PY'
import hashlib
from pathlib import Path
import sys
import tarfile

root = Path(sys.argv[1])
for name, digest in zip(("railpack", "mise"), sys.argv[2:], strict=True):
    archive = root / f"{name}.tar.gz"
    with archive.open("rb") as f:
        if hashlib.file_digest(f, "sha256").hexdigest() != digest:
            raise ValueError(f"{name} archive digest differs from the pin")
    with tarfile.open(archive, "r:gz") as f:
        payload, = [m for m in f if m.isfile() and Path(m.name).name == name]
        (root / name).write_bytes(f.extractfile(payload).read())
    archive.unlink()
PY
docker build --platform "linux/$arch" --iidfile "$work/image.iid" "$work"
image_id="$(cat "$work/image.iid")"
[[ "$image_id" =~ ^sha256:[a-f0-9]{64}$ ]]
docker save --output "$out/railpack.tar" "$image_id"
python3 - "$out" "$arch" <<'PY'
import hashlib
import json
from pathlib import Path
import sys
import tarfile
root = Path(sys.argv[1])
with (root / "railpack.tar").open("rb") as archive:
    digest = hashlib.file_digest(archive, "sha256").hexdigest()
with tarfile.open(root / "railpack.tar") as archive:
    manifest, = json.load(archive.extractfile("manifest.json"))
    if manifest.get("RepoTags"):
        raise ValueError("the dependency image archive unexpectedly contains tags")
    with archive.extractfile(manifest["Config"]) as config:
        config_id = "sha256:" + hashlib.file_digest(config, "sha256").hexdigest()
(root / "railpack.json").write_text(json.dumps({"version": "0.46.1", "platform": "linux/" + sys.argv[2], "archive_sha256": digest, "image_id": config_id}, sort_keys=True) + "\n")
PY
