#!/bin/bash
# Live check for rfc GHA-011 on bbb-invoices: a SCRATCH gha-scaleset daemon
# with two profiles (scale sets gha-adm-a, gha-adm-b), each runner min 12
# CPUs / 4 GiB, on a host pinned to 16 allocatable CPUs (host.capacity 18,
# reserve 2). probe-admission.yaml gives each one job at the
# same time: the second must wait (deferred, job queued at GitHub) until the
# first runner is gone. Also checks the floors on the live runner cgroups
# (cpu.weight, memory.low, io.max IOPS) and the slice protection, and the
# admission metrics/log. Prints "CHECK <name> ok|FAIL <detail>"; cleans up.
# Run as root. Env: BIN, APPKEY, OUT, WAIT (seconds, default 600).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-600}
W=/tmp/gha-admprobe; PORT=19466; M=127.0.0.1:$PORT
exec >>"$OUT" 2>&1
# one probe at a time: a stale one's cleanup would delete this run's scale
# sets and work dir (happened: pkill -f missed "bash ./probe.sh")
exec 9>/run/gha-admprobe.lock
flock -n 9 || { echo "another admission probe is running (/run/gha-admprobe.lock)"; exit 1; }
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
  k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
  for p in adma admb; do "$BIN" -config "$W/c.yaml" -profile $p -delete-scaleset >/dev/null 2>&1 && echo "scale set of $p deleted"; done
  for c in $(docker ps -aq --filter name=gha-admprobe-); do docker rm -f "$c" >/dev/null; done
  # slices: only ours, and the root one only if the daemon created it here
  for s in gha-runners-adma.slice gha-runners-admb.slice; do systemctl stop $s 2>/dev/null; rm -f /run/systemd/system/$s; done
  [ -z "$ROOT_SLICE_BEFORE" ] && { systemctl stop gha-runners.slice 2>/dev/null; rm -f /run/systemd/system/gha-runners.slice; }
  systemctl daemon-reload
  rm -rf "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-admprobe- | wc -l)"
}
trap cleanup EXIT
trap "exit 1" INT TERM   # run cleanup (EXIT) on kill too
ROOT_SLICE_BEFORE=$(cat /run/systemd/system/gha-runners.slice 2>/dev/null)
mkdir -p "$W"; chmod 700 "$W"
# root has no url: two aux profiles only (prod's default profile untouched).
# registryCache as in prod: the firewall chain of gha-ci is shared, a daemon
# without it drops prod's cache rule (happened 2026-11-11, rfc GHA-015).
cat >"$W/c.yaml" <<EOF
maxRunners: 4
labels: []
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
host:
  capacity: {cpus: 18}
  reserve:  {cpus: 2}
runner:
  image: bbb-gha-runner:0.6.3
  network: gha-ci
  idleTimeout: 10m
  resources:
    min: {cpus: 12, memoryMB: 4096}
    max: {cpus: 14, memoryMB: 8192, ioReadIOPS: 4000, ioWriteIOPS: 1500}
    maxWait: 20s
aux:
  adma:
    url: https://github.com/bigbadbyte
    name: gha-adm-a
    maxRunners: 1
    runner: {namePrefix: gha-admprobe-a-}
  admb:
    url: https://github.com/bigbadbyte
    name: gha-adm-b
    maxRunners: 1
    runner: {namePrefix: gha-admprobe-b-, priority: 0}
registryCache: {enabled: true, listen: 10.213.0.1:5500, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "$M"}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 60); do curl -sf "$M/readyz" >/dev/null && break; kill -0 $DPID 2>/dev/null || break; sleep 1; done
if ! kill -0 $DPID 2>/dev/null; then echo "daemon exited:"; cat "$W/daemon.log"; DPID=; exit 1; fi
grep -E 'admission on|runner slices|ERROR|listening' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-220
echo "READY $(date -u +%T)"

# --- wait for both jobs; sample the floors of the first live runner
end=$(( $(date +%s) + WAIT ))
floors=
while [ "$(date +%s)" -lt "$end" ]; do
  if [ -z "$floors" ]; then
    for c in $(docker ps -q --no-trunc --filter name=gha-admprobe-); do
      d=$(find /sys/fs/cgroup/gha.slice -maxdepth 4 -type d -name "docker-$c.scope" | head -1)
      [ -n "$d" ] && floors="$d cpu.weight=$(cat $d/cpu.weight) memory.low=$(cat $d/memory.low) memory.max=$(cat $d/memory.max) io.max=$(tr '\n' ' ' <$d/io.max)" && break
    done
  fi
  curl -s "$M/metrics" > "$W/m.now"; grep -q 'gha_scaleset_admission_deferred_total' "$W/m.now" && cp "$W/m.now" "$W/m.wait"
  [ "$(grep -c 'msg="job completed"' "$W/daemon.log")" -ge 2 ] && break
  sleep 2
done
sleep 5; curl -s "$M/metrics" > "$W/m.after"
echo "--- daemon"
grep -E 'job (started|completed)|no room|maxWait|runner (removed|prep)|admission' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-260

# --- serialisation: B started only after A's runner was removed (or vice versa)
first=$(grep -m1 'msg="job started"' "$W/daemon.log" | grep -oE 'profile=[a-z]+' | cut -d= -f2)
second=$(grep 'msg="job started"' "$W/daemon.log" | grep -v "profile=$first" | head -1 | grep -oE 'profile=[a-z]+' | cut -d= -f2)
t_rm=$(grep -m1 "profile=$first .*msg=\"runner removed\"\|msg=\"runner removed\".*profile=$first" "$W/daemon.log" | grep -oE '^time=[^ ]+' | cut -d= -f2)
t_st=$(grep -m1 "profile=$second .*msg=\"job started\"\|msg=\"job started\".*profile=$second" "$W/daemon.log" | grep -oE '^time=[^ ]+' | cut -d= -f2)
if [ -n "$first" ] && [ -n "$second" ] && [ -n "$t_rm" ] && [ -n "$t_st" ] && [ "$(date -d "$t_st" +%s%N)" -gt "$(date -d "$t_rm" +%s%N)" ]; then
  check admission:serialised ok "$first ran first; $second's job started $(( ($(date -d "$t_st" +%s%N) - $(date -d "$t_rm" +%s%N)) / 1000000 )) ms after $first's runner was removed"
else
  check admission:serialised FAIL "first=$first second=$second removed=$t_rm started=$t_st"
fi
# log lines: msg comes before profile=
grep -q "no room for the runner's min.*profile=$second" "$W/daemon.log" && check admission:deferral-logged ok "$(grep -m1 "no room.*profile=$second" "$W/daemon.log" | grep -oE 'reason="[^"]+"')" || check admission:deferral-logged FAIL
grep -qE "level=ERROR|OCI runtime" "$W/daemon.log" && check runner:starts FAIL "$(grep -m1 -oE 'OCI runtime[^"]{0,200}|level=ERROR.{0,200}' "$W/daemon.log")" || check runner:starts ok "no start errors"
grep -q "longer than runner.resources.maxWait.*profile=$second" "$W/daemon.log" && check admission:maxWait ok "$(grep -m1 "longer than runner.resources.maxWait.*profile=$second" "$W/daemon.log" | grep -oE 'waiting=[^ ]+ maxWait=[^ ]+')" || check admission:maxWait FAIL "no maxWait warning (maxWait 20s)"
n=$(grep -E "^gha_scaleset_admission_deferred_total\{.*profile=\"$second\".*resource=\"cpus\"" "$W/m.after" | awk '{print $NF}')
[ -n "$n" ] && [ "${n%.*}" -ge 1 ] && check metrics:deferred ok "admission_deferred_total{resource=cpus}=$n" || check metrics:deferred FAIL "$n"
grep -E "^gha_scaleset_host_(allocatable|booked)\{resource=\"cpus\"\}" "$W/m.wait" | tr '\n' ' ' | sed 's/^/booked while waiting: /'; echo
grep -qE '^gha_scaleset_host_booked\{resource="cpus"\} 12$' "$W/m.wait" && grep -qE '^gha_scaleset_host_allocatable\{resource="cpus"\} 16$' "$W/m.wait" && check metrics:booked ok "allocatable 16, booked 12 while the other waited" || check metrics:booked FAIL
c=$(grep -E "^gha_scaleset_admission_wait_seconds_count\{.*profile=\"$second\"" "$W/m.after" | awk '{print $NF}')
[ "${c:-0}" = 1 ] && check metrics:wait-histogram ok "count=1 sum=$(grep -E "^gha_scaleset_admission_wait_seconds_sum\{.*profile=\"$second\"" "$W/m.after" | awk '{print $NF}')s" || check metrics:wait-histogram FAIL "$c"
grep -qE "^gha_scaleset_runner_prep_phase_seconds_count\{phase=\"admission\",profile=\"$second\"" "$W/m.after" && check metrics:prep-phase ok "admission phase recorded" || check metrics:prep-phase FAIL
grep -qE '^gha_scaleset_host_booked\{resource="cpus"\} 0$' "$W/m.after" && check admission:released ok "booked 0 after both runners are gone" || check admission:released FAIL "$(grep host_booked "$W/m.after" | tr '\n' ' ')"

# --- floors on the live runner, slices
echo "floors: $floors"
case "$floors" in *"cpu.weight=469 "*|*"cpu.weight=742 "*) check floor:cpu.weight ok "shares 12288 -> $(echo "$floors" | grep -oE 'cpu.weight=[0-9]+') (sysbox 469, runc 742)";; *) check floor:cpu.weight FAIL "$floors";; esac
case "$floors" in *"memory.low=4294967296 "*) check floor:memory.low ok "4 GiB";; *) check floor:memory.low FAIL;; esac
case "$floors" in *"riops=4000 wiops=1500"*) check limit:iops ok "$(echo "$floors" | grep -oE 'riops=[0-9]+ wiops=[0-9]+')";; *) check limit:iops FAIL;; esac
case "$floors" in *"/gha.slice/gha-runners.slice/gha-runners-adm"*) check slice:runner-in-slice ok;; *) check slice:runner-in-slice FAIL "$floors";; esac
r=/sys/fs/cgroup/gha.slice/gha-runners.slice
echo "slices: root memory.low=$(cat $r/memory.low 2>/dev/null) cpu.weight=$(cat $r/cpu.weight 2>/dev/null); profile memory.low=$(cat $r/gha-runners-adma.slice/memory.low 2>/dev/null)"
[ "$(cat $r/cpu.weight 2>/dev/null)" = 800 ] && check slice:cpu.weight ok "100 x 16/2" || check slice:cpu.weight FAIL "$(cat $r/cpu.weight 2>/dev/null)"
[ "$(cat $r/gha-runners-adma.slice/memory.low 2>/dev/null)" = max ] && check slice:profile-memory.low ok "infinity" || check slice:profile-memory.low FAIL
# metrics of a runner inside a slice (the cgroup lookup fix)
grep -q '^gha_scaleset_job_cpu_seconds_count{' "$W/m.after" && check metrics:runner-in-slice ok "job summary recorded for runners in gha-runners*.slice" || check metrics:runner-in-slice FAIL
echo DONE
