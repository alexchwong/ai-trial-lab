#!/usr/bin/env bash
# Bind a real-engine acceptance command to its fresh GitHub-hosted Linux runner.
set -euo pipefail
if [[ "${GITHUB_ACTIONS:-}" != true || "${RUNNER_ENVIRONMENT:-}" != github-hosted || "${RUNNER_OS:-}" != Linux || "$#" -eq 0 ]]; then
  echo "BLOCKED: this harness requires a GitHub-hosted Linux runner and a test command" >&2
  exit 2
fi
unset DOCKER_CONTEXT DOCKER_TLS DOCKER_TLS_VERIFY DOCKER_CERT_PATH AILAB_HOME
export DOCKER_HOST=unix:///var/run/docker.sock
export ATL_TEST_ENGINE=disposable
export ATL_TEST_ENGINE_ID
ATL_TEST_ENGINE_ID="$(docker --host "$DOCKER_HOST" info --format '{{.ID}}')"
export ATL_TEST_ROOT
ATL_TEST_ROOT="$(mktemp -d)"
ATL_TEST_ROOT="$(cd "$ATL_TEST_ROOT" && pwd -P)"
export ATL_TEST_RUN_ID
ATL_TEST_RUN_ID="$(python3 -c 'import secrets; print(secrets.token_hex(16))')"
exec "$@"
