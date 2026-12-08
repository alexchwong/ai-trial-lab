#!/usr/bin/env bash
# Real browser with deterministic setup API states. Live infrastructure runs separately.
set -euo pipefail
out=${1:?Supply an output directory for screenshots and JSON results}
tmp=$(mktemp -d)
export ATL_UI_SCENARIO=setup ATL_UI_URLFILE="$tmp/url" ATL_UI_STOPFILE="$tmp/stop"
go test -tags uifixture -run '^TestUIFixture$' -count=1 -timeout 3m ./internal/atl >"$tmp/fixture.log" 2>&1 &
fixture=$!
cleanup() {
  touch "$ATL_UI_STOPFILE"
  wait "$fixture" || true
  rm -rf "$tmp"
}
trap cleanup EXIT
for ((i=0; i<1200; i++)); do
  [[ ! -s "$ATL_UI_URLFILE" ]] || break
  kill -0 "$fixture" 2>/dev/null || break
  sleep 0.1
done
if [[ ! -s "$ATL_UI_URLFILE" ]]; then
  echo 'Setup fixture did not become ready' >&2
  exit 1
fi
ATL_BROWSER_SOURCE_SHA="$(git rev-parse HEAD)" node scripts/ui-check.mjs "$ATL_UI_URLFILE" phase-one "$out"
touch "$ATL_UI_STOPFILE"
wait "$fixture"
