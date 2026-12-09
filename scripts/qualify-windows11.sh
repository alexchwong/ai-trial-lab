#!/usr/bin/env bash
# Invoke from WSL2. Windows PowerShell performs all host-side VM operations.
set -euo pipefail
automatic=false
if [[ $# == 1 && $1 == --automatic ]]; then
  automatic=true
elif [[ $# != 2 ]]; then
  echo "Usage: $0 <offline Windows 11 template VHDX> <guest PSCredential CLIXML> (WSL paths)" >&2
  exit 2
fi
if ! $automatic; then
  base=$(realpath -m -- "$1")
  credential=$(realpath -m -- "$2")
fi
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
mkdir -p dist/windows-qualification
staging=$(mktemp -d)
commit=$(git rev-parse HEAD)
short=$(git rev-parse --short=7 HEAD)
bundle=$(mktemp --suffix=.zip "dist/windows-qualification/atl-win11-$short-XXXXXXXX")
stage=host-preflight
finish() {
  result=$?
  trap - EXIT
  python3 "$root/scripts/package-wsl-qualification.py" "$staging/evidence" "$bundle" "$commit" "$stage" "$result"
  rm -rf -- "$staging"
  printf 'Windows 11 diagnostics: %s/%s\n' "$root" "$bundle"
  if $automatic; then explorer.exe /select,"$(wslpath -w "$bundle")" >/dev/null 2>&1 || true; fi
  if $automatic && ((result != 0)); then exit 20; fi
  exit "$result"
}
trap finish EXIT
mkdir "$staging/evidence"
if ! command -v powershell.exe >/dev/null || ! command -v wslpath >/dev/null ||
   [[ $(uname -r) != *microsoft*WSL2* ]]; then
  echo 'Run from a Windows 11 WSL2 session with Windows interop enabled.' | tee "$staging/evidence/host-error.txt" >&2
  exit 1
fi
if ! $automatic && [[ ! -f "$base" || ! -f "$credential" ]]; then
  echo 'Provide the offline Windows 11 template and its local administrator credential.' | tee "$staging/evidence/host-error.txt" >&2
  exit 1
fi
if $automatic; then
  stage=github-access
  if ! command -v gh >/dev/null; then
    archive=gh_2.83.2_linux_amd64
    curl -fsSL "https://github.com/cli/cli/releases/download/v2.83.2/$archive.tar.gz" -o "$staging/gh.tgz"
    printf '%s  %s\n' ca6e7641214fbd0e21429cec4b64a7ba626fd946d8f9d6d191467545b092015e "$staging/gh.tgz" | sha256sum -c -
    tar -xzf "$staging/gh.tgz" -C "$staging" "$archive/bin/gh"
    export PATH="$staging/$archive/bin:$PATH"
  fi
  if ! gh auth status --hostname github.com >/dev/null 2>&1; then
    export GH_CONFIG_DIR="$staging/gh-config"
    gh auth login --hostname github.com --git-protocol https --web --insecure-storage
  fi
fi
stage=download-exact-ci-artifacts
run=$(gh run list --repo alexchwong/ai-trial-lab --workflow windows-host.yml --commit "$commit" --event push --branch devel \
  --limit 1 --json databaseId --jq '.[0].databaseId // empty')
if [[ ! "$run" =~ ^[0-9]+$ ]]; then
  echo 'The checkout has no pushed Windows package-build run.' | tee "$staging/evidence/host-error.txt" >&2
  exit 1
fi
if $automatic; then
  stage=await-exact-ci-candidate
  echo "Checking Windows CI run $run for $short. Qualification will continue when its packages pass."
  gh run watch "$run" --repo alexchwong/ai-trial-lab --exit-status --interval 45
  stage=download-exact-ci-artifacts
fi
mkdir -p "$staging/artifacts/candidate" "$staging/artifacts/cache" "$staging/artifacts/legacy"
gh run download "$run" --repo alexchwong/ai-trial-lab --name windows-activation-package --dir "$staging/artifacts"
gh run download "$run" --repo alexchwong/ai-trial-lab --name windows-migration-candidate --dir "$staging/artifacts/candidate"
gh run download "$run" --repo alexchwong/ai-trial-lab --name windows-cache-qualification-packages --dir "$staging/artifacts/cache"
gh run download "$run" --repo alexchwong/ai-trial-lab --name windows-pre-part-b-fixture --dir "$staging/artifacts/legacy"
python3 scripts/check_artifact.py --expect-commit ec03c4062ce30251dc34afd93704233dc5fcd102 "$staging"/artifacts/legacy/*.zip
python3 scripts/check_artifact.py --expect-commit "$commit" "$staging"/artifacts/wsl-activation-variant-*/*.zip
python3 scripts/check_artifact.py --expect-commit "$commit" --lifecycle-rollout-candidate "$staging"/artifacts/candidate/*.zip
python3 scripts/check_artifact.py --expect-commit "$commit" --lifecycle-candidate-test "$staging"/artifacts/cache/variant-*/*.zip
printf '%s\n' "$run" > "$staging/evidence/github-run.txt"
git archive --format=zip -o "$staging/source.zip" "$commit"
git show "$commit:scripts/qualify-windows11.ps1" > "$staging/qualify-windows11.ps1"
if $automatic; then
  git show "$commit:scripts/qualify-windows11-template.ps1" > "$staging/qualify-windows11-template.ps1"
  host_args=(-Automatic)
else
  host_args=(-BaseDisk "$(wslpath -wa "$base")" -GuestCredential "$(wslpath -wa "$credential")")
fi
stage=hyperv-qualification
powershell.exe -NoProfile -STA -ExecutionPolicy Bypass -File "$(wslpath -w "$staging/qualify-windows11.ps1")" \
  -InputRoot "$(wslpath -w "$staging")" -Commit "$commit" "${host_args[@]}"
stage=completed
