#!/usr/bin/env bash
# Preliminary worker capability check on a preflighted disposable engine.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
if [[ "${1:-}" == --github-wsl ]]; then
  if [[ "$(uname -r)" != *microsoft*WSL2* || "$(id -u)" != 0 ]]; then
    echo "This mode must run in the disposable Windows Server WSL test distro." >&2
    exit 2
  fi
  unset DOCKER_CONTEXT DOCKER_TLS DOCKER_TLS_VERIFY DOCKER_CERT_PATH AILAB_HOME
  export DOCKER_HOST=unix:///var/run/docker.sock ATL_TEST_ENGINE=disposable
  export ATL_TEST_ENGINE_ID ATL_TEST_ROOT ATL_TEST_RUN_ID
  ATL_TEST_ENGINE_ID="$(docker info --format '{{.ID}}')"
  ATL_TEST_ROOT="$(mktemp -d)"
  ATL_TEST_RUN_ID="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
  shift
fi
admission=begin
if [[ "${1:-}" == --resume ]]; then
  admission=resume
  shift
fi
snapshotter=native
case "${1:-}" in
  "") ;;
  --snapshot-benchmark|--snapshot-benchmark-pair) ;;
  --overlayfs|--snapshot-benchmark-overlay) snapshotter=overlayfs ;;
  *) echo 'Unexpected worker probe argument.' >&2; exit 2 ;;
esac
if [[ "$#" -gt 1 ]]; then
  echo 'Unexpected worker probe argument.' >&2
  exit 2
fi
python3 "$here/atl_test_engine.py" "$admission"
if [[ "${1:-}" == --snapshot-benchmark-pair ]]; then
  # Reuse the bound engine and its recorded inventory. Each child owns and
  # cleans a separate worker volume before the next preflight resumes.
  bash "$here/check-pinned-buildkit-worker.sh" --resume --snapshot-benchmark-overlay
  bash "$here/check-pinned-buildkit-worker.sh" --resume --snapshot-benchmark
  exit 0
fi

engine_os="$(docker info --format '{{.OSType}}')"
arch="$(docker info --format '{{.Architecture}}')"
case "$engine_os/$arch" in
  linux/x86_64|linux/amd64) digest=6f24907d444607e49a0049e4a117c76b6daf928e528248c5e43fa2db74bc8624 ;;
  linux/aarch64|linux/arm64) digest=f121c8bb481ab98a8581d4279ec63e8451cd11ff9df7346dfce72604b718bb89 ;;
  *) echo "Unsupported test engine $engine_os/$arch" >&2; exit 1 ;;
esac
image="docker.io/moby/buildkit@sha256:$digest"
network="atl_app_worker_${ATL_TEST_RUN_ID}"
volume="atl_worker_${ATL_TEST_RUN_ID}_state"
label="atl.qualification.run=${ATL_TEST_RUN_ID}"
container= network_id= volume_created=
cleanup() {
  status="$?"
  trap - EXIT
  if [ -n "$container" ]; then
    if [ "$status" -ne 0 ]; then docker logs "$container" 2>&1 | tail -40 || :; fi
    docker rm -f "$container" >/dev/null || status=1
  fi
  if [ -n "$volume_created" ]; then docker volume rm "$volume" >/dev/null || status=1; fi
  if [ -n "$network_id" ]; then docker network rm "$network_id" >/dev/null || status=1; fi
  python3 "$here/atl_test_engine.py" checkpoint || status=1
  exit "$status"
}
trap cleanup EXIT

printf 'Engine %s %s | kernel %s | worker %s\n' "$(docker version --format '{{.Server.Version}}')" "$engine_os/$arch" "$(uname -r)" "$image"
getent ahostsv4 registry-1.docker.io >/dev/null
docker pull "$image"
network_id="$(docker network create --internal --label "$label" "$network")"
docker volume create --label "$label" "$volume" >/dev/null
volume_created=1
opts=()
for capability in AUDIT_WRITE CHOWN DAC_OVERRIDE FOWNER FSETID KILL MKNOD NET_BIND_SERVICE NET_RAW SETFCAP SETGID SETPCAP SETUID SYS_CHROOT; do
  opts+=(--cap-add "$capability")
done
security="$(docker info --format '{{json .SecurityOptions}}')"
if [[ "$security" == *apparmor* ]]; then opts+=(--security-opt apparmor=unconfined); fi
container="$(docker create --name "atl_worker_${ATL_TEST_RUN_ID}" --label "$label" \
  --network "$network" --restart no --init --log-driver json-file --log-opt max-size=10m --log-opt max-file=3 \
  --user 1000:1000 --memory 4294967296 --memory-swap 4294967296 --cpus 2 --pids-limit 256 \
  --cap-drop ALL --security-opt seccomp=unconfined --security-opt systempaths=unconfined "${opts[@]}" \
  --tmpfs /tmp:rw,nosuid,nodev,size=67108864 --mount "type=volume,source=$volume,target=/home/user/.local/share/buildkit" \
  "$image" "--oci-worker-snapshotter=$snapshotter")"
docker inspect --format 'User={{.Config.User}} Entrypoint={{json .Config.Entrypoint}} Cmd={{json .Config.Cmd}} Privileged={{.HostConfig.Privileged}} CapAdd={{json .HostConfig.CapAdd}} CapDrop={{json .HostConfig.CapDrop}} SecurityOpt={{json .HostConfig.SecurityOpt}}' "$container"
docker start "$container" >/dev/null
for _ in {1..20}; do
  if [[ "$(docker inspect --format '{{.State.Running}}' "$container")" != true ]]; then
    echo 'Pinned worker exited before it became ready.' >&2
    exit 1
  fi
  if workers="$(timeout 3s docker exec "$container" buildctl --addr unix:///run/user/1000/buildkit/buildkitd.sock debug workers 2>/dev/null)" &&
     awk 'NR > 1 && NF > 1 { found=1 } END { exit !found }' <<<"$workers"; then
    printf '%s\n' "$workers"
    profile="$(timeout 5s docker exec "$container" buildctl --addr unix:///run/user/1000/buildkit/buildkitd.sock debug workers --verbose)"
    if ! awk -v expected="$snapshotter" '
      $1 == "ID:" { ids++ }
      $1 == "org.mobyproject.buildkit.worker.snapshotter:" { sn++; if ($2 != expected) bad=1 }
      $1 == "org.mobyproject.buildkit.worker.executor:" { ex++; if ($2 != "oci") bad=1 }
      $1 == "org.mobyproject.buildkit.worker.oci.process-mode:" { pm++; if ($2 != "sandbox") bad=1 }
      END { exit !(ids == 1 && sn == 1 && ex == 1 && pm == 1 && !bad) }
    ' <<<"$profile"; then
      echo "Worker did not report one sandboxed OCI worker with the requested $snapshotter snapshotter." >&2
      exit 1
    fi
    echo "Pinned sandboxed $snapshotter worker is ready."
    case "${1:-}" in
      --snapshot-benchmark|--snapshot-benchmark-overlay)
        bash "$here/compare-buildkit-storage.sh" "$container" "$snapshotter" ;;
    esac
    exit 0
  fi
  sleep 1
done
echo 'Pinned worker did not return a worker ID.' >&2
exit 1
