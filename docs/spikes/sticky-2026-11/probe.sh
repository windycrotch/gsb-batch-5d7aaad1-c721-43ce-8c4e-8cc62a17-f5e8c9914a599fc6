#!/bin/bash
# Live check for rfc GHA-026 runner.sticky on bbb-invoices: a SCRATCH daemon
# with one sticky profile (scale set gha-st-probe, maxRunners 1) per runtime
# given in RUNTIME (sysbox-runc | runc | host), runs
# probe-sticky.yaml (two jobs in a row), then -sticky-reset.
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up everything.
# Run as root. Env: BIN, IMAGE, APPKEY, OUT, RUNTIME, WAIT (default 1500).
set -u
BIN=${BIN:?}; IMAGE=${IMAGE:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; RUNTIME=${RUNTIME:?}; WAIT=${WAIT:-1500}
W=/tmp/gha-stprobe; V=/srv/gha-stprobe
exec >>"$OUT" 2>&1
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  "$BIN" -config "$W/c.yaml" -profile default -sticky-reset >/dev/null 2>&1
  "$BIN" -config "$W/c.yaml" -profile default -delete-scaleset >/dev/null 2>&1 && echo "scale set deleted"
  for c in $(docker ps -aq --filter name=gha-stprobe-); do docker rm -fv "$c" >/dev/null; done
  for u in $(systemctl list-units 'gha-host-runner-*' --no-legend --plain | awk '{print $1}'); do systemctl stop "$u"; done
  for m in $(findmnt -rn -o TARGET | grep '^/var/lib/gha-host-runners' | sort -r); do umount -l "$m"; done
  rm -rf "$W" "$V" /var/lib/gha-host-runners/runners /var/lib/gha-host-runners/sticky
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-stprobe- | wc -l) sticky-images=$(docker images -q 'gha-sticky/*' | wc -l) sticky-volumes=$(docker volume ls -q | grep -c '^gha-sticky-') host-/=$(ls / | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W" "$V/shared"; chmod 700 "$W"; chown 1001:1001 "$V/shared"; chmod 0750 "$V/shared"
cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-st-probe
labels: []
maxRunners: 1
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $IMAGE
  runtime: $RUNTIME
  allowedRuntimes: [sysbox-runc, runc, host]
  network: gha-ci
  namePrefix: gha-stprobe-
  sticky: {enabled: true}
  timeouts: {idle: 30m}
volumes: {shared: {hostPath: $V/shared}, repo: {hostPath: ""}, workflow: {hostPath: ""}}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 300); do grep -q 'msg=listening' "$W/daemon.log" && break; sleep 1; done
grep -E 'msg=listening|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo "READY $(date -u +%T)"
end=$(( $(date +%s) + WAIT ))
mkdir -p "$W/logs"
while [ "$(date +%s)" -lt "$end" ]; do
  # keep every runner container's log (they are removed after the job)
  for c in $(docker ps -aq --filter name=gha-stprobe-); do docker logs "$c" > "$W/logs/$c.log" 2>&1; done
  [ "$(grep -c 'msg="job completed"' "$W/daemon.log")" -ge 2 ] && break
  sleep 1
done
sleep 10
echo "--- daemon"
grep -E 'runner (started|removed)|job (started|completed)|sticky|ERROR|WARN' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//' | cut -c1-190
echo "--- runner logs (errors)"
for f in "$W"/logs/*.log; do echo "## $(basename "$f")"; grep -vE 'INFO|^\s*$' "$f" | tail -8 | cut -c1-200; done
echo "--- probes"
sort -u "$V/shared/probe-results" 2>/dev/null
n=$(grep -c 'msg="job completed".*result=succeeded' "$W/daemon.log"); [ "$n" -ge 2 ] && check jobs:succeeded ok "$n" || check jobs:succeeded FAIL "$n"
for c in first:clean first:apt second:apt-kept second:root-file-kept second:docker-image-kept second:work-kept; do
  grep -q "PROBE sticky:$c ok" "$V/shared/probe-results" 2>/dev/null && check $c ok || check $c FAIL
done
r=$(grep -oE 'runner started.* name=gha-stprobe-[0-9a-f]+' "$W/daemon.log" | grep -oE 'gha-stprobe-[0-9a-f]+' | sort -u | wc -l)
check runners:distinct info "$r distinct runner names (one fresh JIT registration each)"
kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; DPID=
"$BIN" -config "$W/c.yaml" -profile default -sticky-reset && check reset:cmd ok || check reset:cmd FAIL
case "$RUNTIME" in
  host) [ -z "$(ls /var/lib/gha-host-runners/sticky 2>/dev/null)" ] && check reset:gone ok || check reset:gone FAIL ;;
  *) [ "$(docker images -q 'gha-sticky/*' | wc -l)" = 0 ] && [ "$(docker volume ls -q | grep -c '^gha-sticky-')" = 0 ] && check reset:gone ok || check reset:gone FAIL ;;
esac
echo DONE
