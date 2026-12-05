#!/usr/bin/env bash
# Exit 0 if no shipped file changed since TAG, 1 otherwise (release guard).
set -euo pipefail
TAG="${1:?tag}"
cd "$(dirname "$0")/.."
SHIPPED=(cmd internal web recipes packaging scripts/build-release.sh go.mod VERSION README.md LICENSE docs/Owner_Guide.md.txt)
if git diff --quiet "$TAG" HEAD -- "${SHIPPED[@]}"; then exit 0; fi
git diff --stat "$TAG" HEAD -- "${SHIPPED[@]}" >&2
exit 1
