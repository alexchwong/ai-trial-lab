#!/bin/bash
# AI Trial Lab: prepare the dedicated "ailab" WSL distro.
# Runs as root inside the distro, invoked by the Windows launcher with a
# fixed argument vector. Idempotent: each stage records a checkpoint.
#   $1 = stage: user | engine | supervisor | verify
#   $2 = (supervisor stage) Linux path of the release folder
set -euo pipefail
STAGE="${1:?stage}"
CHK=/var/lib/ailab-bootstrap
LAB_USER=ailab
# Docker's published apt signing key fingerprint (download.docker.com).
DOCKER_KEY_FPR="9DC858229FC7DD38854AE2D88D81803C0EBFCD88"

marker="$CHK/installation-id"
check_installation() {
  [[ "$1" =~ ^[0-9a-f]{32}$ ]] &&
    [[ -d "$CHK" && ! -L "$CHK" && "$(stat -c '%u:%a' -- "$CHK")" == 0:755 ]] &&
    [[ -f "$marker" && ! -L "$marker" && "$(stat -c '%u:%a' -- "$marker")" == 0:644 ]] &&
    [[ "$(cat -- "$marker")" == "$1" ]]
}

done_stage() { touch "$CHK/$1.done"; }

case "$STAGE" in
record-installation)
  ID="${2:?installation ID}"
  [[ "$ID" =~ ^[0-9a-f]{32}$ ]]
  mkdir -m 0755 -- "$CHK"
  temp=$(mktemp "$CHK/.installation-XXXXXX")
  trap 'rm -f -- "$temp"' EXIT
  printf '%s\n' "$ID" > "$temp"
  chmod 0644 "$temp"
  sync -- "$temp"
  ln -T -- "$temp" "$marker"
  sync -f -- "$CHK"
  ;;
check-installation)
  check_installation "${2:?installation ID}"
  ;;
user)
  check_installation "${2:?installation ID}"
  if ! id "$LAB_USER" >/dev/null 2>&1; then
    useradd --create-home --uid 1000 --shell /bin/bash "$LAB_USER" 2>/dev/null || useradd --create-home --shell /bin/bash "$LAB_USER"
  fi
  cat > /etc/wsl.conf <<EOF
[boot]
systemd=true
[user]
default=$LAB_USER
[interop]
enabled=true
appendWindowsPath=false
[automount]
options="metadata,umask=022"
EOF
  done_stage user
  ;;
engine)
  check_installation "${2:?installation ID}"
  if docker info >/dev/null 2>&1 && docker compose version --short >/dev/null 2>&1; then
    usermod -aG docker "$LAB_USER"
    runuser -u "$LAB_USER" -- docker info --format '{{.ID}}'
    runuser -u "$LAB_USER" -- docker compose version --short
    done_stage engine
    exit 0
  fi
  if [[ -n "$(dpkg --audit)" ]]; then
    echo "The package manager has an interrupted operation. Resolve it before retrying ATL setup." >&2
    exit 4
  fi
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq ca-certificates curl gnupg
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /tmp/docker.asc
  FPR=$(gpg --show-keys --with-colons /tmp/docker.asc | awk -F: '/^fpr/ {print $10; exit}')
  if [ "$FPR" != "$DOCKER_KEY_FPR" ]; then
    echo "Docker signing key fingerprint mismatch ($FPR); refusing to continue" >&2; exit 3
  fi
  mv /tmp/docker.asc /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  . /etc/os-release
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" > /etc/apt/sources.list.d/docker.list
  apt-get update -qq
  # Versions are pinned by release engineering in deps.json after qualification;
  # AILAB_DOCKER_VERSION (if set) selects that exact package version.
  if [ -n "${AILAB_DOCKER_VERSION:-}" ]; then
    apt-get install -y -qq "docker-ce=${AILAB_DOCKER_VERSION}" "docker-ce-cli=${AILAB_DOCKER_VERSION}" containerd.io docker-compose-plugin
  else
    apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-compose-plugin
  fi
  usermod -aG docker "$LAB_USER"
  systemctl enable docker >/dev/null 2>&1 || true
  docker version --format '{{.Server.Version}}' > "$CHK/engine.version" 2>/dev/null || true
  done_stage engine
  ;;
supervisor)
  SRC="${2:?release folder}"
  install -d -m 0755 "$CHK" /opt/ailab
  install -m 0755 "$SRC/linux/ailab" /opt/ailab/ailab
  for h in "$SRC"/linux/ailab-helper-linux-*; do install -m 0755 "$h" /opt/ailab/; done
  # The package manifest identifies this exact candidate to qualification.
  if [ -f "$SRC/MANIFEST.json" ]; then install -m 0644 "$SRC/MANIFEST.json" /opt/ailab/MANIFEST.json; fi
  done_stage supervisor
  ;;
verify)
  systemctl is-active --quiet docker || systemctl start docker
  runuser -u "$LAB_USER" -- docker info --format '{{.ID}}'
  runuser -u "$LAB_USER" -- docker compose version --short
  ;;
*)
  echo "unknown stage $STAGE" >&2; exit 2;;
esac
