#!/usr/bin/env bash
# Real browser with deterministic setup API states. Live infrastructure runs separately.
set -euo pipefail
out=${1:?Supply an output directory for screenshots and JSON results}
tmp=$(mktemp -d)
scenario=${2:-deterministic}
case "$scenario" in
  deterministic) fixture_scenario=deterministic ;;
  phase-two) fixture_scenario=phase-two ;;
  shutdown) fixture_scenario=shutdown ;;
  *) echo "Unknown scenario: $scenario" >&2; exit 2 ;;
esac
export ATL_UI_SCENARIO="$fixture_scenario" ATL_UI_URLFILE="$tmp/url" ATL_UI_STOPFILE="$tmp/stop"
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
  tail -n 30 "$tmp/fixture.log" | sed -E 's/(bootstrap\?t=)[^[:space:]]+/\1[redacted]/g' >&2
  exit 1
fi
ATL_BROWSER_SOURCE_SHA="$(git rev-parse HEAD)" node scripts/ui-check.mjs "$ATL_UI_URLFILE" "$scenario" "$out"
touch "$ATL_UI_STOPFILE"
wait "$fixture"
