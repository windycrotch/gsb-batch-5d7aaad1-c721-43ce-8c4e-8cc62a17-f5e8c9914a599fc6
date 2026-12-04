#!/bin/bash
# Live check for rfc GHA-026 phase 1 on bbb-invoices: a SCRATCH daemon
# (scale set gha-to-probe, prefix gha-toprobe-, shares the prod network,
# firewall, cache and DNS forwarder) with
#   runner.timeouts: {start: 1m, job: 2m}, minRunners: 1
#   1. start: the warm runner uses a STUCK image (entrypoint sleeps before
#      starting the runner, so runner_start never comes): it must be
#      replaced after ~1m, repeatedly; then the image is switched back.
#   2. job: probe-timeouts.yaml sleeps 10 min: its runner must
#      be removed ~2m after the job started (GitHub fails the job).
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up everything.
# Run as root. Env: BIN, IMAGE, APPKEY, OUT.
set -u
BIN=${BIN:?}; IMAGE=${IMAGE:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}
W=/tmp/gha-toprobe; M=127.0.0.1:19468
exec >>"$OUT" 2>&1
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  "$BIN" -config "$W/c.yaml" -delete-scaleset -profile default >/dev/null 2>&1 && echo "scale set deleted"
  for c in $(docker ps -aq --filter name=gha-toprobe-); do docker rm -fv "$c" >/dev/null; done
  docker rmi gha-stuck-runner:probe >/dev/null 2>&1
  rm -rf "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-toprobe- | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W"; chmod 700 "$W"
# stuck image: same runner image, entrypoint never gets to the runner
printf 'FROM %s\nENTRYPOINT ["/bin/sh","-c","echo entrypoint $(date +%%s.%%N) > /run/gha-phases; sleep 3600"]\n' "$IMAGE" | docker build -q -t gha-stuck-runner:probe - >/dev/null
write_cfg() { cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-to-probe
labels: []
minRunners: 1
maxRunners: 1
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $1
  network: gha-ci
  namePrefix: gha-toprobe-
  timeouts: {start: 1m, job: 2m, idle: 30m}
volumes: {repo: {hostPath: ""}, workflow: {hostPath: ""}}
metrics: {listen: "$M"}
logLevel: info
EOF
chmod 600 "$W/c.yaml"; }
start_daemon() { STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >>"$W/daemon.log" 2>&1 & DPID=$!; }
stop_daemon() { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; DPID=; }

# 1. start timeout
write_cfg gha-stuck-runner:probe
start_daemon
sleep 200
n=$(grep -c 'msg="runner timed out".*timeout=start' "$W/daemon.log")
first=$(grep -m1 'msg="runner started"' "$W/daemon.log" | grep -oE 'time=[^ ]+' | cut -d= -f2)
firstto=$(grep -m1 'timeout=start' "$W/daemon.log" | grep -oE 'time=[^ ]+' | cut -d= -f2)
[ "$n" -ge 2 ] && check start:replaced ok "$n replacements in 200s; first after $(( $(date -d "$firstto" +%s) - $(date -d "$first" +%s) ))s (limit 60s, checked every tick)" || check start:replaced FAIL "$n"
curl -s "http://$M/metrics" | grep -q 'reason="start_timeout"' && check start:metric ok || check start:metric FAIL
stop_daemon
for c in $(docker ps -aq --filter name=gha-toprobe-); do docker rm -fv "$c" >/dev/null; done

# 2. job timeout (healthy image)
write_cfg "$IMAGE"
: > "$W/daemon.log"
start_daemon
for _ in $(seq 60); do grep -q 'msg=listening' "$W/daemon.log" && break; sleep 1; done
sleep 60   # the warm runner boots (and must NOT be replaced: it starts in time)
grep -q 'timeout=start' "$W/daemon.log" && check start:healthy-kept FAIL "healthy runner replaced" || check start:healthy-kept ok
echo "READY $(date -u +%T)"
end=$(( $(date +%s) + 900 ))
while [ "$(date +%s)" -lt "$end" ]; do grep -q 'timeout=job' "$W/daemon.log" && break; sleep 5; done
sleep 20
js=$(grep -m1 'msg="job started"' "$W/daemon.log" | grep -oE 'time=[^ ]+' | cut -d= -f2)
jt=$(grep -m1 'timeout=job' "$W/daemon.log" | grep -oE 'time=[^ ]+' | cut -d= -f2)
if [ -n "$jt" ]; then check job:removed ok "$(( $(date -d "$jt" +%s) - $(date -d "$js" +%s) ))s after job start (limit 120s)"; else check job:removed FAIL; fi
grep -q 'msg="job completed".*result=failed' "$W/daemon.log" && check job:github-failed ok || check job:github-failed info "$(grep 'job completed' "$W/daemon.log" | grep -oE 'result=[a-z]+')"
curl -s "http://$M/metrics" | grep -q 'reason="job_timeout"' && check job:metric ok || check job:metric FAIL
echo "--- daemon"
grep -E 'runner (started|removed|timed out)|job (started|completed)|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//' | cut -c1-170
echo DONE
