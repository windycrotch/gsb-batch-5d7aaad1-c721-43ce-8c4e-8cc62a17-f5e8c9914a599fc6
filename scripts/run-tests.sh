#!/usr/bin/env bash
# Run the OpenEncoder test suite, including the cancel/restart state
# transition tests in api/jobflow, api/server and api/worker.
#
# Infrastructure:
#   * Postgres: the test harness auto-provisions oe-test-pg on
#     127.0.0.1:55433 via Docker when available, or uses OPENENCODER_TEST_DSN.
#     If no Postgres is reachable the DB-backed tests skip; the pure
#     state-rule tests in api/jobflow always run.
#   * Redis: an in-process miniredis double backs the real gocraft/work
#     enqueuer and worker pool by default. Set OPENENCODER_TEST_REDIS_ADDR
#     (e.g. 127.0.0.1:6380 from docker-compose.test.yml) to use a real Redis.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

# Prefer a reachable module proxy; fall back to the local module cache.
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOSUMDB="${GOSUMDB:-off}"

echo "==> go vet ./..."
go vet ./...

echo "==> go test ./... -count=1 $*"
go test ./... -count=1 "$@"
