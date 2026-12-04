#!/bin/bash
# Live check for rfc GHA-017 phase A on bbb-invoices: a SCRATCH daemon with
# two aux profiles on one host, gha-rt-sysbox (sysbox-runc) and gha-rt-runc
# (runc, acknowledged in the root runner.allowedRuntimes), sharing the prod
# network/firewall/cache/DNS forwarder (adopted, unchanged). Runs
# probe-runtimes.yaml (one job per runtime), collects the
# PROBE lines from the runners' _diag logs, scrapes runtime_info and the
# runner metrics. Prints "CHECK <name> ok|FAIL <detail>". Cleans up.
# Run as root. Env: BIN, APPKEY, OUT, WAIT (seconds, default 900),
# DAEMON_USER (rfc GHA-026: run the daemon with user: <it>; host runners
# then go through the root parent's privilege helper).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-900}
W=/tmp/gha-rtprobe; V=/srv/gha-rtprobe; M=127.0.0.1:19467
exec >>"$OUT" 2>&1
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
  k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
  for p in sb rc ho; do "$BIN" -config "$W/c.yaml" -profile $p -delete-scaleset >/dev/null 2>&1 && echo "scale set of $p deleted"; done
  for c in $(docker ps -aq --filter name=gha-rtprobe-); do docker rm -fv "$c" >/dev/null; done
  for m in $(findmnt -rn -o TARGET | grep -E "^/run/gha-scaleset/stage/(sb|rc)-shared" | sort -r); do umount -l "$m"; done
  rm -rf "$W" "$V"
  for u in $(systemctl list-units 'gha-host-runner-*' --no-legend --plain | awk '{print $1}'); do systemctl stop "$u"; done
  for m in $(findmnt -rn -o TARGET | grep '^/var/lib/gha-host-runners/runners' | sort -r); do umount -l "$m"; done
  rm -rf /var/lib/gha-host-runners/runners
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-rtprobe- | wc -l) volumes-dangling=$(docker volume ls -qf dangling=true | wc -l) host-units=$(systemctl list-units 'gha-host-runner-*' --no-legend | wc -l) host-/=$(ls / | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W" "$V/sb" "$V/rc" "$V/ho"; chmod 700 "$W"; chown 1001:1001 "$V/sb" "$V/rc" "$V/ho"; chmod 0750 "$V/sb" "$V/rc" "$V/ho"
HOSTROOT=$(ls / | wc -l)
echo "dangling volumes before: $(docker volume ls -qf dangling=true | wc -l)"
cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-rt-unused
labels: []
maxRunners: 2
minRunners: 0
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: ${IMAGE:-ghcr.io/bigbadbyte/lib-devops/gha-runner:0.15.1}
  allowedRuntimes: [sysbox-runc, runc, host]
  network: gha-ci
  registries: [docker.io, ghcr.io]
  idleTimeout: 10m
volumes: {repo: {hostPath: ""}, workflow: {hostPath: ""}}
registryCache: {enabled: true, listen: auto, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "$M", runLabels: true}
logLevel: info
${DAEMON_USER:+user: $DAEMON_USER}
aux:
  sb:
    url: https://github.com/bigbadbyte
    name: gha-rt-sysbox
    labels: []
    maxRunners: 1
    runner: {runtime: sysbox-runc, namePrefix: gha-rtprobe-sb-}
    volumes: {shared: {hostPath: $V/sb}}
  ho:
    url: https://github.com/bigbadbyte
    name: gha-rt-host
    labels: []
    maxRunners: 1
    runner: {runtime: host, namePrefix: gha-rtprobe-ho-}
    volumes: {shared: {hostPath: $V/ho}}
  rc:
    url: https://github.com/bigbadbyte
    name: gha-rt-runc
    labels: []
    maxRunners: 1
    runner: {runtime: runc, namePrefix: gha-rtprobe-rc-}
    volumes: {shared: {hostPath: $V/rc}}
EOF
chmod 600 "$W/c.yaml"
# aux only: the root has no url, so it is only the template
sed -i '/^url: /d; /^name: gha-rt-unused/d' "$W/c.yaml"
# with user:, the dropped daemon reads its state dir and the app key via handoff
[ -n "${DAEMON_USER:-}" ] && { mkdir -p "$W/state"; chown "$DAEMON_USER" "$W/state"; chmod 755 "$W"; }
echo "check: $("$BIN" -config "$W/c.yaml" -check 2>&1 | grep -E 'preflight ok|WARN|ERROR|error' | sed -E 's/^time=[^ ]+ //' | cut -c1-220)"
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 300); do [ "$(grep -c 'msg=listening' "$W/daemon.log")" -ge 3 ] && break; sleep 1; done
grep -E 'msg=listening|NOT isolated|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-220
echo "READY $(date -u +%T)"
end=$(( $(date +%s) + WAIT ))
KILLED=
while [ "$(date +%s)" -lt "$end" ]; do
  # adoption: kill -9 the daemon while the host runner runs its job, restart
  if [ -z "$KILLED" ] && grep -q 'profile=ho .*msg="job started"\|msg="job started" profile=ho' "$W/daemon.log"; then
    kill -9 "$DPID"; sleep 3; KILLED=1
    echo "killed -9 at $(date -u +%T); host units: $(systemctl list-units 'gha-host-runner-*' --no-legend | wc -l)"
    STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >>"$W/daemon.log" 2>&1 &
    DPID=$!
  fi
  curl -s "http://$M/metrics?segments=runners" | grep -E '^gha_scaleset_runner_(cpu_seconds_total|disk_used_bytes)' >> "$W/runner-metrics"
  [ "$(grep -c 'msg="job completed"' "$W/daemon.log")" -ge 3 ] && break
  sleep 4
done
sleep 5
echo "--- daemon"
grep -E 'job (started|completed)|runner (started|removed)|NOT isolated|ERROR|WARN' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-220
echo "--- probes"
cat "$V/sb/probe-results" "$V/rc/probe-results" "$V/ho/probe-results" 2>/dev/null | sort -u > "$W/probes"
cat "$W/probes"
n=$(grep -c 'msg="job completed"' "$W/daemon.log"); [ "$n" -ge 3 ] && check jobs:completed ok "$n (runc/host fail by design: rm -rf / in the runner)" || check jobs:completed FAIL "$n"
grep -q 'PROBE runc:bwrap:fixture ok' "$W/probes" && check runc:bwrap ok || check runc:bwrap FAIL "$(grep 'runc:bwrap' "$W/probes" | head -1)"
grep -q 'PROBE runc:docker:run ok' "$W/probes" && check runc:nested-docker ok || check runc:nested-docker FAIL
grep -q 'PROBE sysbox:bwrap:fixture FAIL' "$W/probes" && check sysbox:bwrap-still-fails info "(expected: Sysbox bug)" || check sysbox:bwrap info "$(grep 'sysbox:bwrap' "$W/probes" | head -1)"
grep -q 'PROBE sysbox:docker:run ok' "$W/probes" && check sysbox:nested-docker ok || check sysbox:nested-docker FAIL
grep -q 'NOT isolated.*profile=rc' "$W/daemon.log" && check log:runc-warn ok || check log:runc-warn FAIL
grep -q 'NOT isolated.*profile=sb\|profile=sb .*NOT isolated' "$W/daemon.log" && check log:sysbox-no-warn FAIL || check log:sysbox-no-warn ok
ri=$(curl -s "http://$M/metrics" | grep '^gha_scaleset_runtime_info')
echo "$ri"
echo "$ri" | grep -q 'confinement="container".*runtime="runc"' && echo "$ri" | grep -q 'confinement="userns"' && check metrics:runtime_info ok || check metrics:runtime_info FAIL
grep -q 'runner="gha-rtprobe-rc-' "$W/runner-metrics" && check metrics:runc-runner-series ok || check metrics:runc-runner-series FAIL
grep -q 'gha_scaleset_runner_disk_used_bytes{.*mount="/var/lib/docker".*runner="gha-rtprobe-rc-' "$W/runner-metrics" && check metrics:runc-docker-disk ok || check metrics:runc-docker-disk FAIL "$(grep -o 'gha_scaleset_runner_disk_used_bytes{[^}]*}' "$W/runner-metrics" | sort -u | head -4)"
for c in dev:block dev:mknod-read proc:sysctl sys:write kmod cgroup:nested-limit rmrf:nested; do
  grep -q "PROBE runc:$c ok" "$W/probes" && check runc:$c ok || check runc:$c FAIL "$(grep "PROBE runc:$c " "$W/probes" | head -1)"
done
for c in bwrap:fixture docker:run dev:block dev:mknod-read sys:write kmod cgroup:nested-limit rmrf:nested; do
  grep -q "PROBE host:$c ok" "$W/probes" && check host:$c ok || check host:$c FAIL "$(grep "PROBE host:$c " "$W/probes" | head -1)"
done
grep -q 'runner="gha-rtprobe-ho-' "$W/runner-metrics" && check metrics:host-runner-series ok || check metrics:host-runner-series FAIL
# rm -rf / in the runner kills the runner itself (the job fails, the
# runner is removed and replaced); what matters is that the host isn't hit
for p in ho rc; do
  grep -q "profile=$p .*runner removed.*container exited" "$W/daemon.log" && check rmrf-runner-replaced:$p ok || check rmrf-runner-replaced:$p info "not seen"
done
[ "$(ls / | wc -l)" = "$HOSTROOT" ] && check host-root-unchanged ok "$HOSTROOT entries" || check host-root-unchanged FAIL "$(ls / | wc -l) vs $HOSTROOT"
for u in docker gha-scaleset gha-dns gha-registry-cache; do systemctl is-active -q $u && check host-service:$u ok || check host-service:$u FAIL; done
for d in ho rc; do [ -s "$V/$d/.rmrf-marker" ] && check volume-kept:$d ok || check volume-kept:$d FAIL "shared volume lost files"; done
ls /var/lib/gha-host-runners/rootfs/*/usr/bin/perl >/dev/null 2>&1 && check host:lower-intact ok || check host:lower-intact FAIL
docker run --rm --entrypoint /bin/sh "${IMAGE:-ghcr.io/bigbadbyte/lib-devops/gha-runner:0.15.1}" -c 'test -x /usr/bin/perl' && check runc:image-intact ok || check runc:image-intact FAIL
echo "host units left: $(systemctl list-units 'gha-host-runner-*' --no-legend | wc -l); runner dirs: $(ls /var/lib/gha-host-runners/runners 2>/dev/null | wc -l)"
[ -n "$KILLED" ] && { grep -q 'adopting running leftover runner.*gha-rtprobe-ho-\|profile=ho.*adopting running leftover' "$W/daemon.log" && check host:adopted-after-kill9 ok || check host:adopted-after-kill9 FAIL; }
if [ -n "${DAEMON_USER:-}" ]; then
  grep -q 'privilege helper: root parent serves' "$W/daemon.log" && check privsep:helper-on ok || check privsep:helper-on FAIL
  child=$(pgrep -u "$DAEMON_USER" -f "gs-g26 -config $W/c.yaml" | head -1)
  [ -n "$child" ] && check privsep:daemon-user ok "pid $child uid $(stat -c %u /proc/$child) caps $(grep CapEff /proc/$child/status | cut -f2) nnp $(grep NoNewPrivs /proc/$child/status | cut -f2)" || check privsep:daemon-user FAIL
  [ -n "$child" ] && ls -l /proc/$child/fd 2>/dev/null | grep -c socket | sed 's/^/privsep: sockets held by the daemon: /'
  find / -xdev -type s -newer "$W/c.yaml" 2>/dev/null | grep -v -E '^/(proc|run/user|tmp/\.X)' | head -3 | sed 's/^/new socket file: /'
fi
grep -q 'level=ERROR' "$W/daemon.log" && check log:no-errors FAIL "$(grep -m3 level=ERROR "$W/daemon.log" | cut -c1-200)" || check log:no-errors ok
echo DONE
