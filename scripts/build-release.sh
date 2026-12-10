#!/usr/bin/env bash
# Build per-platform AI Trial Lab (ATL) release folders and archives into dist/.
#
#   scripts/build-release.sh VERSION [targets...]
#   AILAB_KIND=dev|candidate|final (default dev); AILAB_SOURCE_SHA overrides the recorded commit.
#   AILAB_SAFETY_CANDIDATE_TEST=1 builds a separate native Linux qualification archive.
#   AILAB_SAFETY_ROLLOUT_CANDIDATE=1 with AILAB_KIND=candidate builds a native Linux rollout candidate.
#   AILAB_TEST_HELPER_VARIANT=1|2|3 varies the qualification helper's ELF build ID.
#   Zips are deterministic: name AI-Trial-Lab-<version>-<target>-<sha7>.zip, single top-level
#   folder, fixed timestamps, sorted entries, inner MANIFEST.json and SHA256SUMS.
#   targets: linux-amd64 linux-arm64 windows-amd64 windows-arm64 darwin-arm64 darwin-amd64
#
# Linux supervisors are statically linked (cgo + system SQLite) so the WSL
# distro and Linux hosts need no extra libraries. macOS builds must run on
# macOS (cgo against the system SQLite). Cross-compiling linux-arm64 needs
# CC_LINUX_ARM64 (e.g. aarch64-linux-gnu-gcc) with a static libsqlite3.
#
# Signing (optional, reported in dist/SIGNING.txt):
#   WINDOWS_SIGN_CMD  command run as: $WINDOWS_SIGN_CMD <file.exe>
#   MACOS_SIGN_ID     Developer ID Application identity for codesign
#   MACOS_NOTARY_PROFILE  notarytool keychain profile
set -euo pipefail
VERSION="${1:-$("$(dirname "$0")/version.sh")}"; shift || true
TARGETS=("$@")
[ ${#TARGETS[@]} -eq 0 ] && TARGETS=(linux-amd64 windows-amd64)
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist"
KIND="${AILAB_KIND:-dev}"
SAFETY_DISPOSITION=safety_test_only
HELPER_LDFLAGS="-s -w"
if [ "${AILAB_SAFETY_CANDIDATE_TEST:-0}" = 1 ] || [ "${AILAB_SAFETY_ROLLOUT_CANDIDATE:-0}" = 1 ]; then
  host="$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
  if [ "${#TARGETS[@]}" != 1 ] || [[ "$host" != linux-* ]] || { [ "${TARGETS[0]}" != "$host" ] && [ "${TARGETS[0]}" != "windows-${host#linux-}" ]; }; then
    echo 'Lifecycle candidate builds require a Linux builder and one architecture-matched Linux or Windows target.' >&2
    exit 2
  fi
  SAFETY_DISPOSITION=safety_rollout_candidate
  DIST="$DIST/lifecycle-candidate"
  if [ "${AILAB_SAFETY_ROLLOUT_CANDIDATE:-0}" = 1 ]; then
    if [ "$KIND" != candidate ] || [ "${AILAB_SAFETY_CANDIDATE_TEST:-0}" = 1 ] || [ -n "${AILAB_TEST_HELPER_VARIANT:-}" ]; then
      echo 'A lifecycle rollout candidate requires the candidate build kind and its standard helper.' >&2
      exit 2
    fi
    DIST="$DIST/rollout"
  elif [ "$KIND" != dev ]; then
    echo 'Disposable lifecycle test variants require the dev build kind.' >&2
    exit 2
  fi
  if [ "${AILAB_TEST_HELPER_VARIANT:-}" != "" ]; then
    case "$AILAB_TEST_HELPER_VARIANT" in
    1|2|3) ;;
    *) echo 'Select qualification helper variant 1, 2 or 3.' >&2; exit 2 ;;
    esac
    HELPER_LDFLAGS="$HELPER_LDFLAGS -buildid=atl-lifecycle-$AILAB_TEST_HELPER_VARIANT"
    DIST="$DIST/variant-$AILAB_TEST_HELPER_VARIANT"
  fi
elif [ -n "${AILAB_TEST_HELPER_VARIANT:-}" ]; then
  case "$KIND:${TARGETS[*]}:$AILAB_TEST_HELPER_VARIANT" in
    dev:windows-amd64:[123]|dev:windows-arm64:[123])
      HELPER_LDFLAGS="-s -w -buildid=atl-wsl-activation-$AILAB_TEST_HELPER_VARIANT"
      DIST="$DIST/wsl-activation-variant-$AILAB_TEST_HELPER_VARIANT"
      ;;
    *) echo 'A WSL activation variant requires one Windows dev target and variant 1, 2 or 3.' >&2; exit 2 ;;
  esac
fi
OVERLAYFS_LDFLAGS=
if [ "${ATL_WSL_OVERLAYFS_DIAGNOSTIC:-0}" = 1 ] || [ "${ATL_WSL_OVERLAYFS_CANDIDATE:-0}" = 1 ]; then
  if [ "${TARGETS[*]}:$KIND:${AILAB_SAFETY_ROLLOUT_CANDIDATE:-0}" != "windows-amd64:candidate:1" ]; then
    echo 'The OverlayFS profile requires one Windows amd64 rollout-format candidate.' >&2
    exit 2
  fi
  OVERLAYFS_LDFLAGS="-X github.com/alexchwong/ai-trial-lab/internal/ops.packageWorkerSnapshotter=overlayfs"
  if [ "${ATL_WSL_OVERLAYFS_DIAGNOSTIC:-0}" = 1 ]; then
    DIST="$ROOT/dist/wsl-overlayfs-diagnostic"
  fi
fi
mkdir -p "$DIST"
SIGNLOG="$DIST/SIGNING.txt"; : >> "$SIGNLOG"
SHA="${AILAB_SOURCE_SHA:-$(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)}"
SHORT="${SHA:0:7}"
LDV="-X github.com/alexchwong/ai-trial-lab/internal/atl.SafetyDisposition=$SAFETY_DISPOSITION -X github.com/alexchwong/ai-trial-lab/internal/atl.Version=$VERSION -X github.com/alexchwong/ai-trial-lab/internal/atl.SourceSHA=$SHA"
if [ "$SAFETY_DISPOSITION" = safety_rollout_candidate ]; then
  LDV="$LDV -X github.com/alexchwong/ai-trial-lab/internal/atl.SafetyCandidateKind=$KIND"
fi
DIRTY=false; [ -n "$(git -C "$ROOT" status --porcelain 2>/dev/null)" ] && DIRTY=true
EPOCH="$(git -C "$ROOT" log -1 --format=%ct 2>/dev/null || echo 1700000000)"
export SOURCE_DATE_EPOCH="$EPOCH"

helper() { # arch outfile
  CGO_ENABLED=0 GOOS=linux GOARCH="$1" go build -trimpath -ldflags "$HELPER_LDFLAGS" -o "$2" "$ROOT/cmd/ailab-helper"
}

supervisor_linux() { # arch outfile target
  local cc=gcc
  if [ "$1" = arm64 ] && [ "$(go env GOARCH)" != arm64 ]; then
    cc="${CC_LINUX_ARM64:-}"; [ -z "$cc" ] && { echo "skip: set CC_LINUX_ARM64 to cross-compile linux-arm64" >&2; return 1; }
  fi
  CC="$cc" CGO_ENABLED=1 GOOS=linux GOARCH="$1" go build -trimpath -tags netgo,osusergo \
    -ldflags "-s -w $LDV $OVERLAYFS_LDFLAGS -X github.com/alexchwong/ai-trial-lab/internal/atl.PackageTarget=$3 -linkmode external -extldflags -static" -o "$2" "$ROOT/cmd/ailab"
}

owner_guide() { cp "$ROOT/docs/Owner_Guide.md.txt" "$1/"; }

webspell_payload() {
  if [ -n "${ATL_WEBSPELL_PAYLOADS:-}" ]; then
    local source="$ATL_WEBSPELL_PAYLOADS/linux-$2"
    mkdir -p "$1/dependencies"
    cp "$source/webspell.tar" "$source/webspell.json" "$1/dependencies/"
  fi
}

buildctl_payload() {
  [ -n "${ATL_BUILDCTL_PAYLOADS:-}" ] || return 0
  local source="$ATL_BUILDCTL_PAYLOADS/$2"
  mkdir -p "$1/dependencies"
  install -m 0755 "$source/buildctl" "$1/dependencies/buildctl"
  cp "$source/BUILDKit-LICENSE" "$1/dependencies/"
}

railpack_payload() {
  [ -n "${ATL_RAILPACK_PAYLOADS:-}" ] || return 0
  local source="$ATL_RAILPACK_PAYLOADS/linux-$2"
  mkdir -p "$1/dependencies"
  cp "$source/railpack.tar" "$source/railpack.json" "$1/dependencies/"
}

manifest() { # dir target
  local dir="$1"
  python3 - "$dir" "$2" <<PY
import hashlib, json, os, sys
d, target = sys.argv[1], sys.argv[2]
files = {}
for root, _, names in os.walk(d):
    for n in names:
        p = os.path.join(root, n); rel = os.path.relpath(p, d)
        if rel in ("MANIFEST.json", "SHA256SUMS"): continue
        files[rel] = hashlib.sha256(open(p, "rb").read()).hexdigest()
m = {"schema": "ailab.release/1", "name": "AI Trial Lab", "version": "$VERSION", "kind": "$KIND", "target": target,
     "safety_disposition": "$SAFETY_DISPOSITION",
     "source": {"commit": "$SHA", "dirty": $( [ "$DIRTY" = true ] && echo True || echo False ), "pr": os.environ.get("AILAB_PR_NUMBER"),
                "pr_head": os.environ.get("AILAB_PR_HEAD_SHA")},
     "provenance": {"repository": os.environ.get("GITHUB_REPOSITORY"), "workflow": os.environ.get("GITHUB_WORKFLOW"),
                    "run_id": os.environ.get("GITHUB_RUN_ID"), "ref": os.environ.get("GITHUB_REF")},
     "files": dict(sorted(files.items()))}
open(os.path.join(d, "MANIFEST.json"), "w").write(json.dumps(m, indent=2, sort_keys=True) + "\n")
with open(os.path.join(d, "SHA256SUMS"), "w") as f:
    for rel in sorted(files) + ["MANIFEST.json"]:
        f.write(hashlib.sha256(open(os.path.join(d, rel), "rb").read()).hexdigest() + "  " + rel + "\n")
PY
}

archive() { # dir name
  local base; base="$(basename "$1")"
  rm -f "$DIST/$2.zip"
  # Deterministic: fixed mtimes, sorted entries, no extra attributes.
  # Portable fixed timestamp: GNU touch accepts -d @epoch; BSD (macOS) needs -t.
  local stamp; stamp="$(TZ=UTC date -u -d "@$EPOCH" +%Y%m%d%H%M.%S 2>/dev/null || TZ=UTC date -u -r "$EPOCH" +%Y%m%d%H%M.%S)"
  find "$1" -exec env TZ=UTC touch -h -t "$stamp" {} +
  (cd "$DIST" && find "$base" | LC_ALL=C sort | TZ=UTC zip -q -X -D "$2.zip" -@)
  echo "built $DIST/$2.zip ($(du -h "$DIST/$2.zip" | cut -f1))"
}

for t in "${TARGETS[@]}"; do
  os="${t%-*}"; arch="${t#*-}"
  out="$DIST/AI-Trial-Lab-$VERSION-$t"   # single top-level folder inside the zip
  rm -rf "$out"; mkdir -p "$out"
  case "$os" in
  linux)
    supervisor_linux "$arch" "$out/ailab" "$t" || { rm -rf "$out"; continue; }
    helper "$arch" "$out/ailab-helper-linux-$arch"
    cp "$ROOT/packaging/linux/Start AI Lab.desktop" "$out/"
    chmod +x "$out/Start AI Lab.desktop"
    owner_guide "$out"
    webspell_payload "$out" "$arch"
    buildctl_payload "$out" "$t"
    railpack_payload "$out" "$arch"
    if [ "$SAFETY_DISPOSITION" = safety_rollout_candidate ]; then
      cp "$ROOT/scripts/atl_test_engine.py" "$out/atl_test_engine.py"
    fi
    echo "$t: unsigned (Linux releases are verified by SHA256SUMS)" >> "$SIGNLOG"
    ;;
  windows)
    # The Windows stub stays on Windows; the supervisor runs in the lab's WSL distro.
    mkdir -p "$out/linux"
    supervisor_linux "$arch" "$out/linux/ailab" "$t" || { rm -rf "$out"; continue; }
    helper "$arch" "$out/linux/ailab-helper-linux-$arch"
    CGO_ENABLED=0 GOOS=windows GOARCH="$arch" go build -trimpath \
      -ldflags "-s -w -H windowsgui -X main.Version=$VERSION -X main.SourceSHA=$SHA -X main.SafetyDisposition=$SAFETY_DISPOSITION -X main.BuildKind=$KIND" -o "$out/Start AI Lab.exe" "$ROOT/cmd/ailab-win"
    if [ -n "${WINDOWS_SIGN_CMD:-}" ]; then
      $WINDOWS_SIGN_CMD "$out/Start AI Lab.exe" && echo "$t: Start AI Lab.exe signed" >> "$SIGNLOG"
    else
      echo "$t: UNSIGNED Start AI Lab.exe (SmartScreen will warn). Set WINDOWS_SIGN_CMD." >> "$SIGNLOG"
    fi
    owner_guide "$out"
    webspell_payload "$out/linux" "$arch"
    buildctl_payload "$out/linux" "linux-$arch"
    railpack_payload "$out/linux" "$arch"
    if [ "$SAFETY_DISPOSITION" = safety_rollout_candidate ]; then
      cp "$ROOT/scripts/atl_test_engine.py" "$out/atl_test_engine.py"
    fi
    ;;
  darwin)
    [ "$(uname)" = Darwin ] || { echo "skip $t: build macOS releases on macOS" >&2; rm -rf "$out"; continue; }
    app="$out/Start AI Lab.app/Contents"
    mkdir -p "$app/MacOS" "$app/Resources"
    sed "s/__VERSION__/$VERSION/g" "$ROOT/packaging/macos/Info.plist" > "$app/Info.plist"
    CGO_ENABLED=1 GOOS=darwin GOARCH="$arch" go build -trimpath -ldflags "-s -w $LDV -X github.com/alexchwong/ai-trial-lab/internal/atl.PackageTarget=$t" -o "$app/MacOS/ailab" "$ROOT/cmd/ailab"
    # Docker Desktop's VM matches the Mac's architecture.
    helper "$arch" "$app/MacOS/ailab-helper-linux-$arch"
    webspell_payload "$app/MacOS" "$arch"
    buildctl_payload "$app/MacOS" "$t"
    railpack_payload "$app/MacOS" "$arch"
    if [ -n "${MACOS_SIGN_ID:-}" ]; then
      codesign --force --options runtime --timestamp --sign "$MACOS_SIGN_ID" "$app/MacOS/ailab-helper-linux-$arch" "$app/MacOS/ailab" "$out/Start AI Lab.app"
      if [ -n "${MACOS_NOTARY_PROFILE:-}" ]; then
        (cd "$out" && ditto -c -k --keepParent "Start AI Lab.app" /tmp/ailab-notary.zip)
        xcrun notarytool submit /tmp/ailab-notary.zip --keychain-profile "$MACOS_NOTARY_PROFILE" --wait
        xcrun stapler staple "$out/Start AI Lab.app"
        echo "$t: signed and notarised" >> "$SIGNLOG"
      else
        echo "$t: signed, NOT notarised (Gatekeeper will block double-click)" >> "$SIGNLOG"
      fi
    else
      echo "$t: UNSIGNED (Gatekeeper will block double-click). Set MACOS_SIGN_ID and MACOS_NOTARY_PROFILE." >> "$SIGNLOG"
    fi
    owner_guide "$out"
    ;;
  esac
  # Wrapper size target: under 25 MiB per architecture, excluding signatures/prerequisites/apps.
  du -sh "$out" | sed "s|$DIST/||" >> "$DIST/SIZES.txt"
  manifest "$out" "$t"
  archive "$out" "AI-Trial-Lab-$VERSION-$t-$SHORT"
done
if ls "$DIST"/*.zip >/dev/null 2>&1; then
  (cd "$DIST" && { sha256sum ./*.zip 2>/dev/null || shasum -a 256 ./*.zip; } > SHA256SUMS)
fi
cat "$SIGNLOG"
