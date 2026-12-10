#!/usr/bin/env bash
set -euo pipefail
target="${1:?supply one native package target}"
case "$target" in
  linux-amd64|linux-arm64) ;;
  *) echo "unsupported native target: $target" >&2; exit 2 ;;
esac
arch="${target#linux-}"
payloads="$(mktemp -d "${RUNNER_TEMP:-/tmp}/atl-payloads.XXXXXXXX")"
export ATL_WEBSPELL_PAYLOADS="$payloads/webspell"
export ATL_BUILDCTL_PAYLOADS="$payloads/buildctl"
scripts/build-webspell-package.sh "$arch" "$ATL_WEBSPELL_PAYLOADS/linux-$arch"
if [[ "${2:-}" != --without-railpack ]]; then
  export ATL_RAILPACK_PAYLOADS="$payloads/railpack"
  scripts/build-railpack-package.sh "$arch" "$ATL_RAILPACK_PAYLOADS/linux-$arch"
fi
scripts/download-buildctl.sh "$target" "$ATL_BUILDCTL_PAYLOADS/$target"
build() {
  AILAB_KIND=candidate AILAB_SAFETY_ROLLOUT_CANDIDATE=1 scripts/build-release.sh "$(scripts/version.sh)" "$target"
}
build
if [[ "${ATL_CHECK_PACKAGE_REBUILD:-0}" == 1 ]]; then
  first=(dist/lifecycle-candidate/rollout/*.zip)
  test "${#first[@]}" -eq 1
  cp "${first[0]}" "$payloads/original.zip"
  build
  cmp "$payloads/original.zip" "${first[0]}"
fi
sha256sum dist/lifecycle-candidate/rollout/*.zip
