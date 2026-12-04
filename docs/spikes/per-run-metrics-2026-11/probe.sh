#!/bin/bash
# Live check for rfc GHA-013 on bbb-invoices: a SCRATCH gha-scaleset daemon
# (scale set "gha-run-probe", metrics on 127.0.0.1:19465) with
# metrics.{runLabels,exemplars,nativeHistograms,perRun{ttl 4m}} on, scraped by
#   - Prometheus 3 (native histograms + exemplar storage on, protobuf/OpenMetrics)
#   - VictoriaMetrics (vmsingle -promscrape, its own negotiation)
#   - Vector (prometheus_scrape source -> console)
# while two runs of probe-runs.yaml (2 jobs each) run at once.
# After the jobs: daemon restart (persistence), then wait past the ttl
# (expiry). Prints "CHECK <name> ok|FAIL <detail>". Cleans up everything.
# Run as root. Env: BIN, APPKEY, OUT, WAIT (seconds for the 4 jobs, default 900).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}; WAIT=${WAIT:-900}
W=/tmp/gha-runprobe; PORT=19465; NET=gha-runprobe-mon
PROM=prom/prometheus:v3.16.0; VM=victoriametrics/victoria-metrics:v1.156.0; VEC=timberio/vector:0.61.0-debian
exec >>"$OUT" 2>&1
DPID=
check() { echo "CHECK $1 $2 ${3:-}"; }
start_daemon() {
  STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" >>"$W/daemon.log" 2>&1 &
  DPID=$!
  for _ in $(seq 60); do curl -sf "$M/readyz" >/dev/null && break; sleep 1; done
}
stop_daemon() {
  [ -n "$DPID" ] && { kill "$DPID"; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  DPID=
}
cleanup() {
  stop_daemon
  STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 &
  k=$!; sleep 8; kill $k 2>/dev/null; wait $k 2>/dev/null
  "$BIN" -config "$W/c.yaml" -profile default -delete-scaleset >/dev/null 2>&1 && echo "scale set gha-run-probe deleted"
  for c in $(docker ps -aq --filter name=gha-runprobe-); do docker rm -f "$c" >/dev/null; done
  docker network rm "$NET" >/dev/null 2>&1
  rm -rf "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-runprobe- | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W/prom" "$W/vm" "$W/vector"; chmod 700 "$W"
# the monitors reach the daemon over a private bridge; the daemon listens on
# its gateway IP only (not public)
docker network create "$NET" >/dev/null
GW=$(docker network inspect "$NET" -f '{{(index .IPAM.Config 0).Gateway}}')
M=$GW:$PORT
cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-run-probe
labels: []
maxRunners: 4
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: bbb-gha-runner:0.6.3
  network: gha-ci
  registries: [docker.io, ghcr.io]
  namePrefix: gha-runprobe-
  idleTimeout: 10m
registryCache: {enabled: true, listen: 10.213.0.1:5500, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics:
  listen: "$M"
  runLabels: true
  exemplars: true
  nativeHistograms: true
  perRun: {enabled: true, ttl: 4m, maxRuns: 100}
logLevel: info
EOF
chmod 600 "$W/c.yaml"
cat >"$W/prom/prometheus.yml" <<EOF
global: {scrape_interval: 5s}
scrape_configs:
  - job_name: gha
    honor_labels: true                  # our own job="<workflow job>" label
    scrape_native_histograms: true      # Prometheus >= 3.8 (the feature flag is a no-op there)
    always_scrape_classic_histograms: true
    static_configs: [{targets: ["$GW:$PORT"]}]
EOF
cat >"$W/vm/scrape.yml" <<EOF
scrape_configs:
  - job_name: gha
    scrape_interval: 5s
    honor_labels: true
    static_configs: [{targets: ["$GW:$PORT"]}]
EOF
cat >"$W/vector/vector.yaml" <<EOF
sources:
  gha: {type: prometheus_scrape, endpoints: ["http://$GW:$PORT/metrics"], scrape_interval_secs: 5}
sinks:
  out: {type: file, inputs: [gha], path: /out/metrics.ndjson, encoding: {codec: json}}
EOF
chmod -R a+rwX "$W/prom" "$W/vm" "$W/vector"
docker run -d --name gha-runprobe-prom --network "$NET" -p 127.0.0.1:19090:9090 -v "$W/prom:/etc/prometheus" "$PROM" \
  --config.file=/etc/prometheus/prometheus.yml --enable-feature=exemplar-storage --storage.tsdb.path=/prometheus >/dev/null
docker run -d --name gha-runprobe-vm --network "$NET" -p 127.0.0.1:18428:8428 -v "$W/vm:/cfg" "$VM" \
  -promscrape.config=/cfg/scrape.yml -storageDataPath=/tmp/vm >/dev/null
docker run -d --name gha-runprobe-vector --network "$NET" -v "$W/vector:/etc/vector" -v "$W/vector:/out" "$VEC" --config /etc/vector/vector.yaml >/dev/null
start_daemon
grep -E 'msg=listening|ERROR|per-run' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-220
echo "READY $(date -u +%T)"

# --- while the jobs run: live runner series with run labels
end=$(( $(date +%s) + WAIT ))
while [ "$(date +%s)" -lt "$end" ]; do
  curl -s "$M/metrics?segments=runners" > "$W/now"
  grep -q '^gha_scaleset_runner_cpu_seconds_total{.*workflow_run_id="[0-9]' "$W/now" && cat "$W/now" >> "$W/live"
  n=$(grep -c 'msg="job summary"' "$W/daemon.log")
  [ "$n" -ge 4 ] && break
  sleep 3
done
sleep 40   # VictoriaMetrics hides the last 30 s (-search.latencyOffset)
echo "--- daemon"
grep -E 'job (started|completed)|job summary|per-run|ERROR|WARN' "$W/daemon.log" | sed -E 's/^time=[^ ]+T([0-9:]+)\.[0-9]+\+[0-9:]+ /\1 /; s/ profile=default driver=github component=scaler//; s/workflowRef=[^ ]*//' | cut -c1-260

runs=$(grep -oE 'msg="job summary" run=[0-9]+' "$W/daemon.log" | awk -F= '{print $NF}' | sort -u)
nruns=$(echo "$runs" | grep -c .)
[ "$nruns" -ge 2 ] && check runs:distinct ok "$(echo $runs)" || check runs:distinct FAIL "runs=$(echo $runs)"
summ=$(grep -c 'msg="job summary"' "$W/daemon.log"); [ "$summ" -ge 4 ] && check log:job-summary ok "$summ lines" || check log:job-summary FAIL "$summ"
for r in $runs; do
  grep -q "^gha_scaleset_runner_cpu_seconds_total{.*workflow_run_id=\"$r\"" "$W/live" && check runLabels:$r ok \
    "$(grep -oE "^gha_scaleset_runner_cpu_seconds_total\{[^}]*workflow_run_id=\"$r\"[^}]*\}" "$W/live" | grep -oE 'job="[^"]+"|job_id="[^"]{8}|event="[^"]+"' | sort -u | tr '\n' ' ')" \
    || check runLabels:$r FAIL "no live runner series"
done

# --- daemon exposition: text, OpenMetrics, protobuf
curl -s "$M/metrics" > "$W/text"
curl -s -H 'Accept: application/openmetrics-text;version=1.0.0' "$M/metrics" > "$W/om"
grep -q '_bucket{.*# {' "$W/text" && check text:no-exemplars FAIL || check text:no-exemplars ok
grep -qE '^gha_scaleset_job_cpu_seconds_bucket\{.*le="16"\}' "$W/text" && check text:classic-le ok 'le="16"' || check text:classic-le FAIL
ex=$(grep -cE '_bucket\{.* # \{workflow_run_id="[0-9]+"' "$W/om"); [ "$ex" -gt 0 ] && check openmetrics:exemplars ok "$ex buckets, e.g. $(grep -oE '# \{workflow_run_id="[0-9]+"[^}]*\} [0-9.e+]+' "$W/om" | head -1)" || check openmetrics:exemplars FAIL
for r in $runs; do
  c=$(grep -cE "^gha_scaleset_run_job_[a-z_]+_count\{.*workflow_run_id=\"$r\"" "$W/text")
  [ "$c" -gt 0 ] && check perRun:$r ok "$c _count series, cpu: $(grep -E "^gha_scaleset_run_job_cpu_seconds_sum\{.*workflow_run_id=\"$r\"" "$W/text" | grep -oE 'job="[^"]+"|\} [0-9.e+]+' | tr '\n' ' ')" || check perRun:$r FAIL
done
tot=$(grep -E '^gha_scaleset_job_cpu_seconds_count\{.*workflow="probe-runs.yaml"' "$W/text" | awk '{s+=$NF} END{print s+0}')
prs=$(grep -E '^gha_scaleset_run_job_cpu_seconds_count\{.*workflow="probe-runs.yaml"' "$W/text" | awk '{s+=$NF} END{print s+0}')
[ "$tot" = "$prs" ] && check perRun:sums-to-job ok "count job_*=$tot run_job_*=$prs" || check perRun:sums-to-job FAIL "job_*=$tot run_job_*=$prs"
echo "series: text total $(grep -vc '^#' "$W/text"), run_job_* $(grep -c '^gha_scaleset_run_job_' "$W/text"), bytes text $(wc -c <"$W/text") om $(wc -c <"$W/om")"

# --- Prometheus 3
pq() { curl -s "127.0.0.1:19090/api/v1/$1" --data-urlencode "query=$2" ${3:+--data-urlencode "$3"} ${4:+--data-urlencode "$4"}; }
for r in $runs; do
  v=$(pq query "histogram_count(sum(gha_scaleset_run_job_cpu_seconds{workflow_run_id=\"$r\"}))" | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"]["result"];print(d[0]["value"][1] if d else "none")')
  [ "$v" = 2 ] && check prom:native:$r ok "histogram_count=$v (2 jobs)" || check prom:native:$r FAIL "$v"
  v=$(pq query "sum(gha_scaleset_run_job_cpu_seconds_count{workflow_run_id=\"$r\"})" | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"]["result"];print(d[0]["value"][1] if d else "none")')
  [ "$v" = 2 ] && check prom:classic:$r ok "_count=$v" || check prom:classic:$r FAIL "$v"
done
n=$(pq query_exemplars 'gha_scaleset_job_cpu_seconds_bucket' "start=$(( $(date +%s) - 3600 ))" "end=$(date +%s)" | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"];print(sum(len(s["exemplars"]) for s in d), sorted({e["labels"].get("workflow_run_id") for s in d for e in s["exemplars"]}))')
case "$n" in 0*) check prom:exemplars FAIL "$n";; *) check prom:exemplars ok "$n";; esac
v=$(pq query 'histogram_quantile(0.9, sum by (le) (gha_scaleset_job_cpu_seconds_bucket{workflow="probe-runs.yaml"}))' | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"]["result"];print(d[0]["value"][1] if d else "none")')
[ "$v" != none ] && check prom:classic-quantile ok "p90 cpu=$v s" || check prom:classic-quantile FAIL
v=$(pq query 'count by (le) (gha_scaleset_job_cpu_seconds_bucket{workflow="probe-runs.yaml",job="load"})' | python3 -c 'import json,sys;print(sorted({r["metric"]["le"] for r in json.load(sys.stdin)["data"]["result"]}, key=lambda x: float(x))[:4])')
check prom:le-values info "$v"
v=$(pq query 'histogram_quantile(0.9, sum(gha_scaleset_job_cpu_seconds{workflow="probe-runs.yaml"}))' | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"]["result"];print(d[0]["value"][1] if d else "none")')
[ "$v" != none ] && check prom:native-quantile ok "p90 cpu=$v s (native)" || check prom:native-quantile FAIL

# --- VictoriaMetrics
vq() { curl -s "127.0.0.1:18428/api/v1/query" --data-urlencode "query=$1" | python3 -c 'import json,sys;d=json.load(sys.stdin)["data"]["result"];print(d[0]["value"][1] if d else "none")'; }
for r in $runs; do
  v=$(vq "sum(gha_scaleset_run_job_cpu_seconds_count{workflow_run_id=\"$r\"})")
  [ "$v" = 2 ] && check vm:classic:$r ok "_count=$v" || check vm:classic:$r FAIL "$v"
done
v=$(vq 'histogram_quantile(0.9, sum by (le) (gha_scaleset_job_cpu_seconds_bucket{workflow="probe-runs.yaml"}))')
[ "$v" != none ] && check vm:classic-quantile ok "p90 cpu=$v s" || check vm:classic-quantile FAIL
v=$(curl -s "127.0.0.1:18428/api/v1/query" --data-urlencode 'query=count by (le) (gha_scaleset_job_cpu_seconds_bucket{job="load"})' | python3 -c 'import json,sys;print(sorted({r["metric"]["le"] for r in json.load(sys.stdin)["data"]["result"]}, key=lambda x: float(x))[:4])')
check vm:le-values info "$v"
v=$(curl -s "127.0.0.1:18428/api/v1/targets" | python3 -c 'import json,sys;t=json.load(sys.stdin)["data"]["activeTargets"];print([(x["health"],x.get("lastError","")) for x in t])')
case "$v" in *up*) check vm:scrape ok "$v";; *) check vm:scrape FAIL "$v";; esac
docker logs gha-runprobe-vm 2>&1 | grep -iE 'error|cannot' | grep -iv 'deprecat' | head -3

# --- Vector
f=$W/vector/metrics.ndjson
if [ -s "$f" ]; then
  python3 - "$f" "$runs" <<'PY'
import json,sys
rows=[json.loads(l) for l in open(sys.argv[1]) if l.strip()]
runs=sys.argv[2].split()
hist=[r for r in rows if r.get("name")=="gha_scaleset_run_job_cpu_seconds" ]
kinds={k for r in hist for k in r if k in ("aggregated_histogram","histogram","counter","gauge")}
seen=sorted({r.get("tags",{}).get("workflow_run_id") for r in hist})
ok=bool(hist) and all(x in seen for x in runs)
print("CHECK vector:per-run-histogram", "ok" if ok else "FAIL", f"{len(hist)} events, kinds={sorted(kinds)}, runs={seen}")
bad=[r["name"] for r in rows if r.get("name","").endswith("_bucket")]
print("CHECK vector:histograms-parsed", "ok" if not bad else "FAIL", f"{len(rows)} events, stray _bucket names: {len(bad)}")
PY
else check vector:scrape FAIL "no output"; docker logs gha-runprobe-vector 2>&1 | tail -5; fi
docker logs gha-runprobe-vector 2>&1 | grep -iE 'error|warn' | head -3

# --- restart: per-run series come back from the state file
before=$(grep -c '^gha_scaleset_run_job_' "$W/text")
stop_daemon; start_daemon
after=$(curl -s "$M/metrics" | grep -c '^gha_scaleset_run_job_')
[ "$after" = "$before" ] && [ "$before" -gt 0 ] && check perRun:restart ok "$after series after restart ($(stat -c %s "$W/state/per-run-metrics.json") B state)" || check perRun:restart FAIL "before=$before after=$after"

# --- ttl: gone 4 min after the last job ended
last=$(grep 'msg="job summary"' "$W/daemon.log" | tail -1 | grep -oE '^time=[^ ]+' | cut -d= -f2)
sleep $(( $(date -d "$last" +%s) + 250 - $(date +%s) ))
left=$(curl -s "$M/metrics" | grep -c '^gha_scaleset_run_job_')
kept=$(curl -s "$M/metrics" | grep -c '^gha_scaleset_build_info')
[ "$left" = 0 ] && [ "$kept" -gt 0 ] && check perRun:ttl ok "run_job_* gone after ttl, daemon still exporting (build_info=$kept)" || check perRun:ttl FAIL "left=$left kept=$kept"
python3 -c "import json;print('state file entries after ttl:', len(json.load(open('$W/state/per-run-metrics.json'))))"
echo DONE
