#!/bin/bash
# Runs a SCRATCH gha-scaleset daemon on bbb-invoices for the docker login
# probe workflow (rfc GHA-021): own scale set "gha-login-probe", own volumes
# under /srv/gha-loginprobe, own runner prefix, no metrics port. Uses the
# prod network/firewall/registry cache/DNS forwarder as they are (listen
# addresses explicit = the prod ones, so this daemon announces nothing new).
# Waits for the workflow's 5 jobs, stops, deletes the scale set, cleans up.
# Run as root. Env: BIN, IMG (runner image), APPKEY, OUT, WAIT (s, default 1200).
set -u
BIN=${BIN:?}; IMG=${IMG:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-1200}
W=/tmp/gha-loginprobe; V=/srv/gha-loginprobe
exec >>"$OUT" 2>&1
DPID=
SINCE=$(date '+%F %T')
stats() { curl -s --unix-socket /run/gha-registry-cache/control.sock http://c/stats | jq -c '{manifestHits,manifestMisses,blobHits,blobMisses,refused,unknownRunner}'; }
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  "$BIN" -config "$W/c.yaml" -profile default -delete-scaleset >/dev/null 2>&1 && echo "scale set gha-login-probe deleted"
  for c in $(docker ps -aq --filter name=gha-loginprobe-); do docker rm -f "$c" >/dev/null; done
  for m in $(findmnt -rn -o TARGET | grep -E "^($V|/run/gha-scaleset/stage/default-shared-.*loginprobe)" | sort -r); do umount -l "$m"; done
  rm -rf "$V" "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-loginprobe- | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W" "$V/shared"; chmod 700 "$W"; chown 1001:1001 "$V/shared"; chmod 0750 "$V/shared"
cat >"$W/c.yaml" <<YAML
url: https://github.com/bigbadbyte
name: gha-login-probe
labels: []
maxRunners: 5
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $IMG
  network: gha-ci
  registries: [docker.io, ghcr.io]
  namePrefix: gha-loginprobe-
  idleTimeout: 10m
volumes:
  shared: {hostPath: $V/shared}
  repo: {hostPath: ""}
  workflow: {hostPath: ""}
registryCache: {enabled: true, listen: 10.213.0.1:5500, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
dns: {listen: 10.213.0.1:53}
logLevel: info
YAML
chmod 600 "$W/c.yaml"
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 60); do grep -q 'msg=listening' "$W/daemon.log" && break; sleep 1; done
grep -E 'msg=listening|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo "READY $(date -u +%T) image=$IMG"
echo "cache stats before: $(stats)"
end=$(( $(date +%s) + WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  [ "$(grep -c 'msg="job completed"' "$W/daemon.log")" -ge 5 ] && break
  sleep 5
done
sleep 5
echo "--- jobs"
grep -E 'job completed' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//' | cut -c1-200
echo "--- results written by the jobs"
sort -u "$V/shared/probe-results" 2>/dev/null
echo "cache stats after:  $(stats)"
echo "--- registry cache refusals (upstream said no for that runner's credentials)"
journalctl -u gha-registry-cache --since "$SINCE" --no-pager -o cat | grep -E 'refused by upstream' | grep -oE 'repo=[^ ]+ |status=[0-9]+' | paste -sd' ' | sed 's/status=/\n&/g' | sort | uniq -c
echo "--- credentials: grace retries (rfc GHA-030; empty if the relay always won)"
journalctl -u gha-registry-cache --since "$SINCE" --no-pager -o cat | grep -E 'authorized after credentials arrived' | cut -c1-200
echo DONE
