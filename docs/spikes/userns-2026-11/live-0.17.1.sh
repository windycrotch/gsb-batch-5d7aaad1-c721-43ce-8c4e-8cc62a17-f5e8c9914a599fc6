#!/bin/bash
# Live check of the 0.17.1 userns review fixes on bbb-invoices: two SCRATCH
# daemons next to prod (each `user: gha-scaleset`, like prod), one with
# runner.sandbox.host.userns (scale set gha-us-ns) and one without
# (gha-us-plain), sharing the prod network/firewall/DNS forwarder. Waits
# for the bench workflow (.github/workflows/probe-userns.yaml),
# inspects the live runners from the host, prints
# "CHECK <name> ok|FAIL|info <detail>", cleans up.
# Run as root. Env: BIN, APPKEY, OUT, IMAGE, WAIT (seconds, default 900).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; IMAGE=${IMAGE:?}; WAIT=${WAIT:-900}
W=/tmp/gha-us171
exec >>"$OUT" 2>&1
check() { echo "CHECK $1 $2 ${3:-}"; }
PIDS=()
cleanup() {
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done
  for p in "${PIDS[@]}"; do for _ in $(seq 60); do kill -0 "$p" 2>/dev/null || break; sleep 1; done; done
  for d in ns plain; do
    STATE_DIRECTORY=$W/$d/state "$BIN" -config "$W/$d/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
    k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
    "$BIN" -config "$W/$d/c.yaml" -delete-scaleset >/dev/null 2>&1 && echo "scale set gha-us-$d deleted"
  done
  for u in $(systemctl list-units 'gha-host-runner-*' --no-legend --plain | awk '{print $1}'); do systemctl stop "$u"; done
  for c in $(docker ps -aq --filter name=gha-us171-); do docker rm -fv "$c" >/dev/null; done
  for m in $(findmnt -rn -o TARGET | grep '^/var/lib/gha-host-runners/runners' | sort -r); do umount -l "$m"; done
  rm -rf /var/lib/gha-host-runners/runners/gha-us171-* "$W"
  echo "cleanup: host-units=$(systemctl list-units 'gha-host-runner-*' --no-legend | wc -l) runner-dirs=$(ls /var/lib/gha-host-runners/runners 2>/dev/null | wc -l) claims=$(ls /var/lib/gha-host-runners/userns 2>/dev/null | grep -vc '^\.lock$')"
}
trap cleanup EXIT
for d in ns plain; do
  mkdir -p "$W/$d/state"; chown gha-scaleset "$W/$d/state"
  u=false; [ $d = ns ] && u=true
  cat >"$W/$d/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-us-$d
labels: []
maxRunners: 1
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $IMAGE
  runtime: host
  allowedRuntimes: [host]
  namePrefix: gha-us171-$d-
  network: gha-ci
  idleTimeout: 10m
  sandbox: {host: {userns: $u}}
volumes: {shared: {hostPath: ""}, repo: {hostPath: ""}, workflow: {hostPath: ""}}
registryCache: {enabled: false}
metrics: {listen: "127.0.0.1:1947$([ $d = ns ] && echo 1 || echo 2)"}
logLevel: info
user: gha-scaleset
EOF
  chmod 600 "$W/$d/c.yaml"
done
chmod 755 "$W" "$W/ns" "$W/plain"
for d in ns plain; do
  STATE_DIRECTORY=$W/$d/state "$BIN" -config "$W/$d/c.yaml" >"$W/$d/daemon.log" 2>&1 &
  PIDS+=($!)
done
for d in ns plain; do
  for _ in $(seq 180); do grep -q 'msg=listening' "$W/$d/daemon.log" && break; sleep 1; done
  grep -E 'msg=listening|preflight|NOT isolated|ERROR' "$W/$d/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-220
done
echo "READY $(date -u +%T)"
end=$(( $(date +%s) + WAIT )); seen_ns=; seen_plain=
while [ "$(date +%s)" -lt "$end" ]; do
  for d in ns plain; do
    r=$(ls -d /var/lib/gha-host-runners/runners/gha-us171-$d-* 2>/dev/null | head -1)
    [ -n "$r" ] && [ -f "$r/sandbox.json" ] || continue
    eval "[ -n \"\$seen_$d\" ]" && continue
    sleep 5
    eval "seen_$d=1"
    perm=$(stat -c %a "$r/sandbox.json"); [ "$perm" = 600 ] && check $d:spec-0600 ok || check $d:spec-0600 FAIL "$perm"
    dperm=$(stat -c %a "$r" /var/lib/gha-host-runners/runners | tr '\n' ' '); [ "$dperm" = "711 711 " ] && check $d:dirs-0711 ok || check $d:dirs-0711 FAIL "$dperm"
    sudo -u nobody cat "$r/sandbox.json" >/dev/null 2>&1 && check $d:spec-unreadable FAIL "nobody can read it" || check $d:spec-unreadable ok
    sudo -u nobody ls /var/lib/gha-host-runners/runners >/dev/null 2>&1 && check $d:runners-unlistable FAIL || check $d:runners-unlistable ok
    if [ $d = ns ]; then
      np=$(cat "$r/netpid" 2>/dev/null); [ -n "$np" ] && check ns:netpid-in-runner-dir ok "$np" || check ns:netpid-in-runner-dir FAIL
      [ -e "$r/upper/netpid" ] && check ns:no-netpid-in-upper FAIL || check ns:no-netpid-in-upper ok
      [ -n "$np" ] && check ns:uid_map info "$(tr -s ' ' </proc/$np/uid_map | xargs)"
      claim=$(grep -l "$(basename "$r")" /var/lib/gha-host-runners/userns/* 2>/dev/null | head -1)
      [ -n "$claim" ] && check ns:range-claimed ok "slot $(basename "$claim")" || check ns:range-claimed FAIL
      [ "$(stat -c %u "$r/upper")" -ge 1879048192 ] && check ns:upper-owner ok "$(stat -c %u "$r/upper")" || check ns:upper-owner FAIL "$(stat -c %u "$r/upper")"
    fi
  done
  [ "$(grep -c 'msg="job completed"' "$W/ns/daemon.log" "$W/plain/daemon.log" | awk -F: '{s+=$2} END {print s}')" -ge 2 ] && break
  sleep 3
done
sleep 5
for d in ns plain; do
  echo "--- daemon $d"
  grep -E 'job (started|completed)|runner (started|removed)|NOT isolated|ERROR|WARN' "$W/$d/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ driver=github component=scaler//' | cut -c1-220
  n=$(grep -c 'msg="job completed"' "$W/$d/daemon.log"); [ "$n" -ge 1 ] && check $d:job-completed ok "$(grep -m1 'msg="job completed"' "$W/$d/daemon.log" | grep -o 'result=[a-z]*')" || check $d:job-completed FAIL
  grep -q 'level=ERROR' "$W/$d/daemon.log" && check $d:log-no-errors FAIL "$(grep -m2 level=ERROR "$W/$d/daemon.log" | cut -c1-200)" || check $d:log-no-errors ok
done
grep -q 'NOT isolated' "$W/ns/daemon.log" && check ns:no-isolation-warn FAIL || check ns:no-isolation-warn ok
grep -q 'NOT isolated' "$W/plain/daemon.log" && check plain:isolation-warn ok || check plain:isolation-warn FAIL
sleep 20
left=$(ls /var/lib/gha-host-runners/userns 2>/dev/null | grep -v '^\.lock$' | wc -l)
check ns:range-released "$([ "$left" = 0 ] && echo ok || echo info)" "$left claims left (a replacement runner may hold one)"
echo DONE
