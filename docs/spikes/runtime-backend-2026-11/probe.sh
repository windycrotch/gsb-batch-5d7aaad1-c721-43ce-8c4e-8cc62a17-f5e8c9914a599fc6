#!/bin/bash
# Live check for rfc GHA-022 (runtime backend interface, no behaviour change)
# on bbb-invoices: a SCRATCH daemon (scale set "gha-ctr-probe", prefix
# gha-ctrprobe-, own volumes under /srv/gha-ctrprobe, metrics on
# 127.0.0.1:19466) shares the prod network/firewall/cache/DNS forwarder
# (adopted, unchanged). Steps:
#   1. /metrics series (names + label keys) of the OLD binary, idle
#   2. same for the NEW binary, idle: must be identical
#   3. NEW binary runs probe-containers.yaml (6 jobs: per-job
#      volumes, registry cache, nested docker, container jobs) with the DNS
#      forwarder; checks the daemon log and the jobs' PROBE results
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up everything.
# Run as root. Env: OLD, NEW, APPKEY, OUT, WAIT (seconds, default 900).
set -u
OLD=${OLD:?}; NEW=${NEW:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-900}
W=/tmp/gha-g22probe; V=/srv/gha-ctrprobe; M=127.0.0.1:19466
exec >>"$OUT" 2>&1
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
start_daemon() { # $1 binary, $2 log
  STATE_DIRECTORY=$W/state "$1" -config "$W/c.yaml" >>"$2" 2>&1 &
  DPID=$!
  for _ in $(seq 60); do curl -sf "http://$M/readyz" >/dev/null && grep -q 'msg=listening' "$2" && break; sleep 1; done
}
stop_daemon() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  DPID=
}
# series shape: metric name + sorted label keys (values differ between runs)
shape() { curl -s "http://$M/metrics" | grep -v '^#' | sed -E 's/ [^ ]+$//' | python3 -c '
import re,sys
out=set()
for l in sys.stdin:
    l=l.strip()
    if not l: continue
    m=re.match(r"([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(.*)\})?",l)
    keys=sorted(re.findall(r"([a-zA-Z_][a-zA-Z0-9_]*)=\"",m.group(3) or ""))
    out.add(m.group(1)+"{"+",".join(keys)+"}")
print("\n".join(sorted(out)))'; }
cleanup() {
  stop_daemon
  STATE_DIRECTORY=$W/state "$NEW" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
  k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
  "$NEW" -config "$W/c.yaml" -profile default -delete-scaleset >/dev/null 2>&1 && echo "scale set gha-ctr-probe deleted"
  for c in $(docker ps -aq --filter name=gha-ctrprobe-); do docker rm -f "$c" >/dev/null; done
  for m in $(findmnt -rn -o TARGET | grep -E "^($V|/run/gha-scaleset/stage/default-(shared|repo|workflow)-.*ctrprobe)" | sort -r); do umount -l "$m"; done
  rm -rf "$V" "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-ctrprobe- | wc -l) mounts=$(findmnt -rn -o TARGET | grep -c "$V")"
}
trap cleanup EXIT
mkdir -p "$W" "$V/shared" "$V/repos" "$V/workflows"; chmod 700 "$W"
chown 1001:1001 "$V/shared" "$V/repos" "$V/workflows"; chmod 0750 "$V/shared" "$V/repos" "$V/workflows"
cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-ctr-probe
labels: []
maxRunners: 3
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: ghcr.io/bigbadbyte/lib-devops/gha-runner:0.15.1
  runtime: sysbox-runc
  network: gha-ci
  registries: [docker.io, ghcr.io]
  namePrefix: gha-ctrprobe-
  idleTimeout: 10m
volumes:
  shared: {hostPath: $V/shared}
  repo: {hostPath: $V/repos}
  workflow: {hostPath: $V/workflows}
registryCache: {enabled: true, listen: auto, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "$M", runLabels: true}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
for b in OLD NEW; do
  eval bin=\$$b
  echo "== $b $("$bin" -version 2>&1 | head -1) check: $("$bin" -config "$W/c.yaml" -check >/dev/null 2>&1 && echo ok || echo FAIL)"
  start_daemon "$bin" "$W/idle-$b.log"; sleep 12
  shape > "$W/shape-$b"; stop_daemon
done
if [ -s "$W/shape-OLD" ] && diff "$W/shape-OLD" "$W/shape-NEW" >"$W/shape.diff"; then
  check metrics:series-identical ok "$(wc -l <"$W/shape-NEW") series shapes"
else check metrics:series-identical FAIL "$(head -c 600 "$W/shape.diff")"; fi
start_daemon "$NEW" "$W/daemon.log"
grep -E 'msg=listening|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo "READY $(date -u +%T)"
end=$(( $(date +%s) + WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  [ "$(grep -c 'msg="job completed"' "$W/daemon.log")" -ge 6 ] && break
  sleep 5
done
sleep 10
shape > "$W/shape-busy"
echo "--- daemon (jobs, volumes, prep, dns)"
grep -E 'job (started|completed)|volume attached|NOT attached|runner prep|dns|ERROR|WARN' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-200
n=$(grep -c 'msg="job completed".*result=succeeded' "$W/daemon.log"); [ "$n" -ge 6 ] && check jobs:succeeded ok "$n" || check jobs:succeeded FAIL "$n"
n=$(grep -c 'msg="repo volume attached"' "$W/daemon.log"); [ "$n" -ge 6 ] && check volumes:repo-attached ok "$n" || check volumes:repo-attached FAIL "$n"
n=$(grep -c 'msg="workflow volume attached"' "$W/daemon.log"); [ "$n" -ge 6 ] && check volumes:workflow-attached ok "$n" || check volumes:workflow-attached FAIL "$n"
n=$(grep -c 'msg="runner prep"' "$W/daemon.log"); [ "$n" -ge 6 ] && check phases:read ok "$n (FileReader)" || check phases:read FAIL "$n"
grep -q 'level=ERROR' "$W/daemon.log" && check log:no-errors FAIL "$(grep -m3 level=ERROR "$W/daemon.log" | cut -c1-200)" || check log:no-errors ok
grep -q '^gha_scaleset_runner_cpu_seconds_total{' "$W/shape-busy" && check metrics:runner-series ok "(PidSource)" || check metrics:runner-series FAIL
echo "--- results written by the jobs to the shared volume"
sort -u "$V/shared/probe-results" 2>/dev/null
f=$(sort -u "$V/shared/probe-results" 2>/dev/null | grep -c ' FAIL'); check probe:no-FAIL "$([ "$f" = 0 ] && echo ok || echo FAIL)" "$f FAIL lines"
echo DONE
