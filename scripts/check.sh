#!/usr/bin/env bash
# Offline gate: vet (all platforms' build tags), unit, contract and API tests, race detector.
# Pass --integration to also run the real-Docker suite (needs a local Docker Engine >= 25.0.5;
# it uses only the locally imported helper image, no registry and no model).
set -euo pipefail
cd "$(dirname "$0")/.."
test -z "$(gofmt -l cmd internal web integration)" || { gofmt -l cmd internal web integration; echo "gofmt needed" >&2; exit 1; }
python3 -B -m unittest discover -s scripts -p 'test_atl_test_engine.py'
python3 -B -m unittest discover -s scripts -p 'test_wsl_docker_path.py'
go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./cmd/ailab-win
CGO_ENABLED=0 go build -o /dev/null ./cmd/ailab-helper
go test -count=1 ./...
go test -race -count=1 ./internal/ownership ./internal/ops ./internal/atl ./internal/transfer ./cmd/ailab-helper
if command -v node >/dev/null; then node --check web/static/app.js; fi
if [ "${1:-}" = "--integration" ]; then
  go test -tags integration -count=1 ./integration -v
fi
