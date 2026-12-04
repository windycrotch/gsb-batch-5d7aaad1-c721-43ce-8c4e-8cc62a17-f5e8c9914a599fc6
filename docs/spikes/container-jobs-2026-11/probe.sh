#!/bin/bash
# Runs a SCRATCH gha-scaleset daemon on bbb-invoices for the container-jobs
# probe workflow: own scale set "gha-ctr-probe" (runs-on label), own volumes
# under /srv/gha-ctrprobe, own runner name prefix, no metrics port. Shares
# the prod network/firewall/cache (adopted, unchanged). Waits until the
# probe workflow's jobs are done, then stops, deletes the scale set and
# cleans up. Run as root. Env: BIN, APPKEY, OUT, WAIT (seconds, default 900).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-900}
W=/tmp/gha-ctrprobe; V=/srv/gha-ctrprobe
exec >>"$OUT" 2>&1
DPID=
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
  k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
  "$BIN" -config "$W/c.yaml" -profile default -delete-scaleset >/dev/null 2>&1 && echo "scale set gha-ctr-probe deleted"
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
  image: bbb-gha-runner:0.6.3
  network: gha-ci
  registries: [docker.io, ghcr.io]
  namePrefix: gha-ctrprobe-
  idleTimeout: 10m
volumes:
  shared: {hostPath: $V/shared}
  repo: {hostPath: $V/repos}
  workflow: {hostPath: $V/workflows}
registryCache: {enabled: true, listen: 10.213.0.1:5500, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
# root, no user: drop (the scratch daemon shares nothing it could break)
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 60); do grep -q 'msg=listening' "$W/daemon.log" && break; sleep 1; done
grep -E 'msg=listening|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo "READY $(date -u +%T)"
# wait for the 6 jobs: host + 5 dependents
end=$(( $(date +%s) + WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  n=$(grep -c 'msg="job completed"' "$W/daemon.log")
  [ "$n" -ge 6 ] && break
  sleep 5
done
sleep 10
echo "--- daemon (jobs, volumes, prep)"
grep -E 'job (started|completed)|volume attached|NOT attached|runner prep' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-200
echo "--- results written by the jobs to the shared volume"
sort -u "$V/shared/probe-results" 2>/dev/null
echo "--- runner _diag job logs (PROBE lines not in the file, e.g. jobs without the volume)"
for c in $(docker ps -aq --filter name=gha-ctrprobe-); do docker exec "$c" sh -c "grep -h 'PROBE ' /home/runner/_diag/pages/*.log 2>/dev/null" ; done | sed -E 's/^.*(PROBE )/\1/' | sort -u
echo "--- host side"
find "$V" -name '.probe*' -printf '%u:%g %m %p\n' 2>/dev/null | sort
echo DONE
