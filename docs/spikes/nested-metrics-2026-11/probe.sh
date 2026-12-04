#!/bin/bash
# Runs a SCRATCH gha-scaleset daemon on bbb-invoices for the container-jobs
# probe workflow (probe-containers.yaml), collecting the nested
# container metrics (rfc GHA-012): own scale set "gha-ctr-probe", own volumes
# under /srv/gha-ctrprobe, own runner name prefix, metrics on 127.0.0.1:19464,
# scraped every 3 s while the jobs run. Shares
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
metrics: {listen: "127.0.0.1:19464"}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
# root, no user: drop (the scratch daemon shares nothing it could break)
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 60); do grep -q 'msg=listening' "$W/daemon.log" && break; sleep 1; done
grep -E 'msg=listening|ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo "READY $(date -u +%T)"
# scrape while the 2 jobs run; keep the last scrape that had nested series
end=$(( $(date +%s) + WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  curl -s "127.0.0.1:19464/metrics?segments=runners" > "$W/scrape.now" 2>/dev/null
  grep -q '^gha_scaleset_runner_container_cpu_seconds_total' "$W/scrape.now" && cp "$W/scrape.now" "$W/scrape.live"
  grep -q 'role="service"' "$W/scrape.now" && cp "$W/scrape.now" "$W/scrape.service"
  grep -q 'role="step"' "$W/scrape.now" && cp "$W/scrape.now" "$W/scrape.step"
  # raw view of every nested container's config (for the role classification)
  for r in $(docker ps -q --filter name=gha-ctrprobe- --no-trunc); do
    for f in /var/lib/sysbox/docker/"$r"/containers/*/config.v2.json; do
      [ -f "$f" ] && python3 -c "import json,sys;d=json.load(open(sys.argv[1]));c=d['Config'];print('RAW',d['Name'],c.get('Image'),list((c.get('Labels') or {}).keys())[:3],c.get('Entrypoint'),{k:v.get('Aliases') for k,v in (d.get('NetworkSettings') or {}).get('Networks',{}).items()})" "$f" 2>/dev/null
    done
  done >> "$W/raw.log"
  # all 9 jobs of probe-containers.yaml done (by name: GitHub
  # sometimes re-dispatches one, so counting completions is not enough)
  done_jobs=$(grep -oE 'msg="job completed" runner=[^ ]+ job=[^ ]+' "$W/daemon.log" | awk '{print $NF}' | sort -u | wc -l)
  [ "$done_jobs" -ge 9 ] && break
  sleep 3
done
# per-job histograms are recorded when a runner is removed: wait for all
for _ in $(seq 60); do [ -z "$(docker ps -q --filter name=gha-ctrprobe-)" ] && break; sleep 2; done
curl -s "127.0.0.1:19464/metrics?segments=runners" > "$W/scrape.after"
sleep 10
echo "--- daemon (jobs, volumes, prep)"
grep -E 'job (started|completed)|volume attached|NOT attached|runner prep' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-200
echo "--- live per-container series (while jobs ran)"
cat "$W"/scrape.live "$W"/scrape.service "$W"/scrape.step 2>/dev/null | grep -E '^gha_scaleset_runner_container_(cpu_seconds_total\{.*mode="user"|memory_peak_bytes)' | sed -E 's/profile="default",//; s/scale_set="gha-ctr-probe",//; s/repo="bigbadbyte\/lib-devops",//; s/workflow="probe-containers.yaml",//' | sort -u
echo "--- raw nested container configs seen"
sort -u "$W/raw.log" 2>/dev/null | cut -c1-220
echo "--- job_info"
cat "$W"/scrape.* 2>/dev/null | grep -E '^gha_scaleset_runner_job_info' | grep -oE 'job="[^"]+",job_mode="[a-z]+"' | sort -u
echo "--- per-job histograms after the jobs"
grep -E '^gha_scaleset_job_(container_cpu_seconds|cpu_seconds)_count' "$W/scrape.after" | sed -E 's/profile="default",//; s/scale_set="gha-ctr-probe",//; s/repo="bigbadbyte\/lib-devops",//; s/workflow="probe-containers.yaml",//'
grep -E '^gha_scaleset_job_container_cpu_seconds_sum' "$W/scrape.after" | sed -E 's/profile="default",//; s/scale_set="gha-ctr-probe",//; s/repo="bigbadbyte\/lib-devops",//; s/workflow="probe-containers.yaml",//'
echo DONE
