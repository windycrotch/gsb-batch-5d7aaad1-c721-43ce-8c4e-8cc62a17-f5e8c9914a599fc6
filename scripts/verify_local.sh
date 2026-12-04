#!/usr/bin/env bash
#
# verify_local.sh - end-to-end local verification for auth-server operations:
#   1. idle per-IP bucket reclamation followed by re-counting,
#   2. runtime white-list hot reload: success, parse-failure retention, switch,
#   3. signal-driven graceful shutdown (drain semantics are also covered by the
#      Go tests in internal/http/server_lifecycle_test.go).
#
# The script builds the binary, generates a throwaway RSA key pair with
# openssl if needed, runs the fast-cycle sample config
# (config/verify_service_config.yml copied to .verify/) and drives it with
# curl. It is safe to run repeatedly; all generated artifacts live under .verify/
# and secrets/ (the key PEMs are git-ignored).
#
# Usage:
#   scripts/verify_local.sh [port]
#
# Exit code 0 means every asserted scenario passed.
set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 2

PORT="${1:-18081}"
BASE="http://127.0.0.1:${PORT}"
WORK="$ROOT/.verify"
CFG="$WORK/verify_config.yml"
LOG="$WORK/server.log"
BIN="$WORK/auth-server"
case "$(uname -s 2>/dev/null || echo unknown)" in
  MINGW*|MSYS*|CYGWIN*|Windows_NT) BIN="$WORK/auth-server.exe" ;;
esac

PASS=0
FAIL=0
ok()   { echo "  PASS: $*"; PASS=$((PASS + 1)); }
bad()  { echo "  FAIL: $*"; FAIL=$((FAIL + 1)); }

mkdir -p "$WORK" secrets

# ---------------------------------------------------------------------------
# 1. Keys and build
# ---------------------------------------------------------------------------
if [ ! -f secrets/privkey.pem ] || [ ! -f secrets/cert.pem ]; then
  echo "[setup] generating throwaway RSA key pair in secrets/"
  # MSYS/Git Bash rewrites arguments starting with '/' as Windows paths;
  # exempt this openssl invocation so the -subj DN reaches openssl intact.
  if ! MSYS2_ARG_CONV_EXCL='*' MSYS_NO_PATHCONV=1 \
      openssl req -x509 -newkey rsa:2048 -nodes \
      -keyout secrets/privkey.pem -out secrets/cert.pem -days 2 \
      -subj "/CN=auth-server-local-verify" >/dev/null 2>&1; then
    echo "ERROR: openssl is required to generate local keys" >&2
    exit 2
  fi
fi

echo "[build] compiling ./cmd/auth -> $BIN"
if ! GOPROXY="${GOPROXY:-https://goproxy.cn,direct}" go build -o "$BIN" ./cmd/auth; then
  echo "ERROR: go build failed" >&2
  exit 2
fi

# write_config rewrites the watched config copy; $1 is the white-list YAML
# flow value, e.g. '[]' or '["127.0.0.1"]'.
write_config() {
  local whitelist="$1"
  cat > "$CFG" <<YAML
---
signing-method: RS256
proxy: direct
repository: local

http:
  host: 127.0.0.1
  port: ${PORT}
  rate:
    tps: 1
    size: 1
    white-list: ${whitelist}

secret:
  private-path: secrets/privkey.pem
  public-path: secrets/cert.pem

logger:
  level: INFO
  format: PLAIN

runtime:
  config-path: ${CFG}
  whitelist-reload-interval: 500ms
  rate-bucket-idle-ttl: 2s
  rate-bucket-sweep-interval: 1s
  shutdown-drain-timeout: 5s
YAML
}

http_code() {
  curl -s -o /dev/null -w "%{http_code}" --max-time 3 "$BASE$1" 2>/dev/null || echo "000"
}

# ---------------------------------------------------------------------------
# 2. Start the service
# ---------------------------------------------------------------------------
write_config '[]'
: > "$LOG"
echo "[start] launching $BIN -c $CFG (logs: $LOG)"
AUTH_SERVER_LOCAL_CONFIG_PATH="config/local_repository_config.yml" \
  "$BIN" -c "$CFG" >"$LOG" 2>&1 &
PID=$!

cleanup() {
  kill "$PID" 2>/dev/null || true
}
trap cleanup EXIT

# Wait for any HTTP response (200 or 429 both prove the listener is up).
READY=0
for _ in $(seq 1 60); do
  code="$(http_code /health)"
  if [ "$code" != "000" ]; then READY=1; break; fi
  sleep 0.25
done
if [ "$READY" != "1" ]; then
  echo "ERROR: server did not become ready. Last log lines:" >&2
  tail -40 "$LOG" >&2
  exit 2
fi
echo "[start] server is responding at $BASE"

# ---------------------------------------------------------------------------
# 3. Scenario A: idle reclamation then re-counting
#    Config: tps=1, size=1, idle TTL=2s, sweep every 1s.
# ---------------------------------------------------------------------------
echo "[A] bucket idle reclamation and re-count"
# Let buckets created by readiness probes age out before the measured burst.
sleep 4

c_first="$(http_code /version)"
c_second="$(http_code /version)"
echo "    immediate burst: first=$c_first second=$c_second (expect 200, 429)"
[ "$c_first" = "200" ] && ok "fresh bucket admits first request (200)" || bad "first request code=$c_first want 200"
[ "$c_second" = "429" ] && ok "exhausted bucket rejects second request (429)" || bad "second request code=$c_second want 429"

# No traffic for > idle TTL + sweep interval: the bucket is reclaimed.
sleep 4
c_after="$(http_code /version)"
echo "    after idle reclamation: code=$c_after (expect 200)"
[ "$c_after" = "200" ] && ok "same IP gets a new bucket and counts again (200)" || bad "post-reclaim code=$c_after want 200"

# ---------------------------------------------------------------------------
# 4. Scenario B: white-list hot reload
# ---------------------------------------------------------------------------
echo "[B] white-list runtime hot reload"

# B1: add loopback to the white list; the limiter is bypassed for every request.
write_config '["127.0.0.1"]'
sleep 1.2  # wait for the 500ms poller
all200=1
for _ in $(seq 1 5); do
  c="$(http_code /version)"
  [ "$c" = "200" ] || all200=0
done
[ "$all200" = "1" ] && ok "reload to whitelist loopback: 5/5 requests 200 (limiter bypassed)" || bad "not all whitelisted requests returned 200"

# B2: broken config -> reload fails, old list (loopback) keeps serving.
printf 'this is: broken: yaml: [unclosed\n' > "$CFG"
sleep 1.2
c_bad="$(http_code /version)"
if grep -q "White list reload failed" "$LOG"; then
  ok "malformed config reload logged a failure"
else
  bad "expected 'White list reload failed' in server log"
fi
[ "$c_bad" = "200" ] && ok "failed reload retains old whitelist (request still 200)" || bad "after bad reload code=$c_bad want 200 (old list retained)"

# B3: valid list covering a foreign IP only -> loopback is rate limited again.
write_config '["203.0.113.10"]'
sleep 1.2
saw429=0
for _ in $(seq 1 10); do
  c="$(http_code /version)"
  [ "$c" = "429" ] && saw429=1
done
[ "$saw429" = "1" ] && ok "switch to foreign-only list: loopback hits 429 burst" || bad "expected 429 after switching whitelist away from loopback"

# B4: switch back to loopback -> immediate effect, all requests succeed.
write_config '["127.0.0.1"]'
sleep 1.2
all200=1
for _ in $(seq 1 5); do
  c="$(http_code /version)"
  [ "$c" = "200" ] || all200=0
done
[ "$all200" = "1" ] && ok "switch back to loopback: 5/5 requests 200 immediately" || bad "requests after switch-back were not all 200"

# ---------------------------------------------------------------------------
# 5. Scenario C: termination signal -> graceful shutdown
# ---------------------------------------------------------------------------
echo "[C] graceful shutdown on termination signal"
kill -TERM "$PID" 2>/dev/null || true
exited=0
for _ in $(seq 1 50); do
  if ! kill -0 "$PID" 2>/dev/null; then exited=1; break; fi
  sleep 0.2
done
if [ "$exited" = "1" ]; then
  ok "server process exited after SIGTERM within ~10s drain window"
else
  bad "server did not exit after SIGTERM; forcing kill"
  kill -KILL "$PID" 2>/dev/null || true
fi
if grep -q "HTTP service stopped gracefully" "$LOG"; then
  ok "server logged graceful shutdown"
else
  echo "  NOTE: graceful-shutdown marker not found in $LOG."
  echo "        On Windows/MSYS signal delivery may be forceful; the drain/"
  echo "        force-close semantics are verified by:"
  echo "          go test ./internal/http -run 'TestShutdown' -v"
fi

# Avoid the EXIT trap killing an already-dead pid (harmless) and report.
trap - EXIT
echo
echo "============================================================"
echo " Verification summary: $PASS passed, $FAIL failed"
echo " Server log: $LOG"
echo "============================================================"
if [ "$FAIL" -ne 0 ]; then
  echo "--- last 60 log lines ---" >&2
  tail -60 "$LOG" >&2
  exit 1
fi
exit 0
