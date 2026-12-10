#!/usr/bin/env bash
# Called with the running, verified worker from check-pinned-buildkit-worker.sh.
set -euo pipefail

worker="$1"
snapshotter="$2"
work=/home/user/.local/share/buildkit/atl-storage-probe
addr=unix:///run/user/1000/buildkit/buildkitd.sock
guest() { docker exec "$worker" "$@"; }

printf 'ATL_STORAGE_PROBE: pinned %s worker; local synthetic input; no Railpack, npm or registry in solve\n' "$snapshotter"
guest sh -ec 'printf "guest kernel: "; uname -r; printf "storage: "; df -k "$1"' sh "${work%/*}"

# Write the same 128 MiB and 8,192 independent files on both hosts. Loading
# the fixture precedes the measurements. BusyBox tar extracts into the same
# guest filesystem where the native worker will create its snapshots.
guest mkdir "$work"
python3 - <<'PY' | docker exec -i "$worker" tar -xf - -C "$work"
import io
import sys
import tarfile

with tarfile.open(fileobj=sys.stdout.buffer, mode="w|") as archive:
    def add(name, body):
        info = tarfile.TarInfo(name)
        info.size = len(body)
        archive.addfile(info, io.BytesIO(body))

    for label, directories, files in (("small", 1, 16), ("large", 128, 64)):
        prefix = f"{label}/"
        for directory in range(directories):
            for file in range(files):
                content = f"{directory:03d}/{file:02d}\n".encode().ljust(16384, b"x")
                add(f"{prefix}tree/{directory:03d}/{file:02d}", content)
        dockerfile = "FROM scratch\nCOPY tree /tree/\n"
        for suffix in range(1, 4):
            add(f"{prefix}markers/{suffix}", f"{suffix}\n".encode())
            dockerfile += f"COPY markers/{suffix} /markers/{suffix}\n"
        add(prefix + "Dockerfile", dockerfile.encode())
PY

for sample in small large; do
  printf 'ATL_STORAGE_PROBE baseline %s start\n' "$sample"
  timeout 180s docker exec "$worker" sh -ec '
    cd "$1/$2"
    time cp -a tree "$1/baseline-$2"
    time sync -f "$1/baseline-$2"
  ' sh "$work" "$sample"

  printf 'ATL_STORAGE_PROBE BuildKit %s start\n' "$sample"
  time timeout 360s docker exec "$worker" buildctl --addr "$addr" build \
    --frontend dockerfile.v0 --local "context=$work/$sample" --local "dockerfile=$work/$sample" \
    --opt platform=linux/amd64 --no-cache --progress plain --output type=tar,dest=/dev/null
  printf 'ATL_STORAGE_PROBE BuildKit %s complete\n' "$sample"
done
