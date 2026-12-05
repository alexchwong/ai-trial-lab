#!/usr/bin/env bash
# Offline checkpoint gate: vet (all platforms' build tags), unit and API tests.
# Pass --integration to also run the real-Docker suite (needs Docker Engine >= 25.0.5).
set -euo pipefail
cd "$(dirname "$0")/.."
go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./cmd/ailab-win
go test -count=1 ./...
go test -race -count=1 ./internal/jobs ./internal/lab ./cmd/ailab-helper
if [ "${1:-}" = "--integration" ]; then
  go test -tags integration -count=1 ./integration -v
fi
