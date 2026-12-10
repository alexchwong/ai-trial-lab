#!/usr/bin/env bash
set -euo pipefail
if (( $# != 2 )); then
  echo 'Usage: bash scripts/download-buildctl.sh <linux-amd64|linux-arm64|darwin-amd64|darwin-arm64> <empty-directory>' >&2
  exit 2
fi
target="$1"
out="$2"
case "$target" in
  linux-amd64) hash=b248c2b91698aafef11818fe8b681dc5e341581f7d5676709ff45ca1f29b0408 ;;
  linux-arm64) hash=46c7d1799250bd8b31266ed718715ab9d3464bad0455d5bfbe48e2eeb92ca965 ;;
  darwin-amd64) hash=35f1f05051c50473c98644aaca7965523dbcf509d02bfa10c1f6627f2295ceaf ;;
  darwin-arm64) hash=69a84f3d350caa927b398a8ff65130b02b28e72e80d083893dea17606682df86 ;;
  *) echo 'Unsupported buildctl target' >&2; exit 2 ;;
esac
mkdir -p "$out"
if [ -n "$(ls -A "$out")" ]; then
  echo 'buildctl output directory must be empty' >&2
  exit 2
fi
version=v0.35.1
curl -fsSL "https://github.com/moby/buildkit/releases/download/$version/buildkit-$version.$target.tar.gz" -o "$out/release.tar.gz"
python3 - "$out" "$hash" <<'PY'
import hashlib
from pathlib import Path
import sys
import tarfile

out = Path(sys.argv[1])
archive = out / "release.tar.gz"
with archive.open("rb") as f:
    if hashlib.file_digest(f, "sha256").hexdigest() != sys.argv[2]:
        raise ValueError("BuildKit release asset differs from the approved pin")
with tarfile.open(archive, "r:gz") as tar:
    payload = tar.extractfile("bin/buildctl")
    (out / "buildctl").write_bytes(payload.read())
(out / "buildctl").chmod(0o755)
archive.unlink()
PY
curl -fsSL https://raw.githubusercontent.com/moby/buildkit/412cc86ad3c4252b82e929f9b1b1ad167376ded8/LICENSE -o "$out/BUILDKit-LICENSE"
