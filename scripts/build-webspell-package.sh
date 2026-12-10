#!/usr/bin/env bash
set -euo pipefail

if (( $# != 2 )) || [[ "$1" != amd64 && "$1" != arm64 ]]; then
  echo 'Usage: bash scripts/build-webspell-package.sh <amd64|arm64> <empty-output-directory>' >&2
  exit 2
fi
arch="$1"
out="$2"
root="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$out"
if [[ -n "$(ls -A "$out")" ]]; then
  echo 'webSpell package output directory must be empty' >&2
  exit 2
fi

docker build --platform "linux/$arch" --iidfile "$out/webspell.iid" "$root/packaging/webspell"
image_id="$(cat "$out/webspell.iid")"
[[ "$image_id" =~ ^sha256:[a-f0-9]{64}$ ]]
docker save --output "$out/webspell.tar" "$image_id"
python3 - "$out" "$arch" <<'PY'
import hashlib
import json
from pathlib import Path
import sys
import tarfile

out = Path(sys.argv[1])
with (out / "webspell.tar").open("rb") as archive:
    digest = hashlib.file_digest(archive, "sha256").hexdigest()
with tarfile.open(out / "webspell.tar") as archive:
    manifest, = json.load(archive.extractfile("manifest.json"))
    if manifest.get("RepoTags"):
        raise ValueError("the dependency image archive unexpectedly contains tags")
    with archive.extractfile(manifest["Config"]) as config:
        config_id = "sha256:" + hashlib.file_digest(config, "sha256").hexdigest()
(out / "webspell.json").write_text(json.dumps({
    "version": "0.2.1",
    "platform": "linux/" + sys.argv[2],
    "archive_sha256": digest,
    "image_id": config_id,
}, sort_keys=True) + "\n", encoding="utf-8")
(out / "webspell.iid").unlink()
PY
