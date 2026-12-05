#!/usr/bin/env bash
# Print the release version from VERSION (the single version source).
set -euo pipefail
V="$(tr -d '[:space:]' < "$(dirname "$0")/../VERSION")"
[[ "$V" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?$ ]] || { echo "invalid VERSION: $V" >&2; exit 1; }
echo "$V"
