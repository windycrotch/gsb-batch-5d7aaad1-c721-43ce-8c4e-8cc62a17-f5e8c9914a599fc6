#!/bin/bash
# Results: footprint-registry2-2026-11-05.txt; zot numbers (same phases) in rfc GHA-006 §2b.
# GHA-006: resource footprint of registry:2 as pull-through cache (same phases
# and images as the zot run). Runs as root inside a throwaway Sysbox runner,
# detached; progress goes to /out/foot.out. Every pull has a hard timeout.
set -u
exec >>/out/foot.out 2>&1
REG=registry:2
PT=300   # per-pull timeout, seconds
say() { echo; echo "== $(date +%H:%M:%S) $*"; }

dockerd >/tmp/dd.log 2>&1 & for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
echo '{"insecure-registries":["127.0.0.1:5600","127.0.0.1:5601"]}' >/etc/docker/daemon.json
kill "$(pidof dockerd)"; while pidof dockerd >/dev/null; do sleep 0.3; done
dockerd >/tmp/dd.log 2>&1 & for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
timeout 120 docker pull -q "$REG" >/dev/null
docker image ls --format '{{.Repository}}:{{.Tag}} {{.Size}}' | grep registry

sample() { # <container> <file>
  local pid hz; pid=$(docker inspect -f '{{.State.Pid}}' "$1"); hz=$(getconf CLK_TCK)
  while [ -r "/proc/$pid/stat" ]; do
    echo "$(date +%s.%N) $(awk '/^VmRSS/{print $2}' /proc/$pid/status) $(awk -v hz="$hz" '{print ($14+$15)/hz}' /proc/$pid/stat) $(awk '/^Threads/{print $2}' /proc/$pid/status)" >>"$2"
    sleep 0.5
  done
}
summ() { # <file> <label>
  awk -v l="$2" 'NR==1{t0=$1;c0=$3} {if($2>m)m=$2; t=$1; c=$3; r=$2; th=$4}
    END{d=t-t0; printf "  %-18s RSS end %6.1f MiB  peak %6.1f MiB  CPU %6.2fs over %6.1fs (avg %5.1f%% of one core)  threads %s\n", l, r/1024, m/1024, c-c0, d, (d>0?(c-c0)/d*100:0), th}' "$1"
}
start_s() { : >"$2"; sample "$1" "$2" >/dev/null 2>&1 </dev/null & echo $!; }  # detach from $(...) stdout
pull() { # <ref>  -> prints outcome
  local t0 rc; t0=$(date +%s)
  timeout "$PT" docker pull -q "$1" >/dev/null 2>&1; rc=$?
  case $rc in 0) echo "    ok    $(( $(date +%s) - t0 ))s $1";; 124) echo "    HUNG  >${PT}s $1 (killed by timeout)";; *) echo "    FAIL  rc=$rc $1";; esac
}
rmi_all() { docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^127\.0\.0\.1:' | xargs -r docker rmi -f >/dev/null 2>&1; docker image prune -af >/dev/null 2>&1; true; }
wall() { awk -v a="$1" -v b="$(date +%s.%N)" 'BEGIN{printf "%.1f", b-a}'; }

SET1=(actions/actions-runner:2.338.1 cloudnative-pg/postgresql:16 linuxserver/nginx:latest)
SET2=(linuxserver/code-server:latest linuxserver/syncthing:latest containerd/busybox:1.36 project-zot/zot-minimal-linux-amd64:v2.1.23)
G=127.0.0.1:5600   # registry:2 -> ghcr.io
H=127.0.0.1:5601   # registry:2 -> docker.io

mkdir -p /srv/r-ghcr /srv/r-hub
docker run -d --name reg --network host -v /srv/r-ghcr:/var/lib/registry -e REGISTRY_HTTP_ADDR=$G -e REGISTRY_PROXY_REMOTEURL=https://ghcr.io "$REG" >/dev/null
docker run -d --name reghub --network host -v /srv/r-hub:/var/lib/registry -e REGISTRY_HTTP_ADDR=$H -e REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io "$REG" >/dev/null
for hp in $G $H; do for _ in $(seq 60); do curl -fs -o /dev/null "http://$hp/v2/" && break; sleep 0.5; done; done

say "idle 20s after start"
a=$(start_s reg /tmp/reg.idle); b=$(start_s reghub /tmp/hub.idle); sleep 20; kill "$a" "$b"
summ /tmp/reg.idle "reg(ghcr) idle"; summ /tmp/hub.idle "reghub idle"

say "cold pull: 3 ghcr images + python:3.12-slim (hub)"
a=$(start_s reg /tmp/reg.cold); b=$(start_s reghub /tmp/hub.cold); t=$(date +%s.%N)
for i in "${SET1[@]}"; do pull "$G/$i"; done; pull "$H/library/python:3.12-slim"
echo "  wall $(wall "$t")s"; kill "$a" "$b"; summ /tmp/reg.cold "reg(ghcr) cold"; summ /tmp/hub.cold "reghub cold"
rmi_all

say "warm pull: same images from cache"
a=$(start_s reg /tmp/reg.warm); b=$(start_s reghub /tmp/hub.warm); t=$(date +%s.%N)
for i in "${SET1[@]}"; do pull "$G/$i"; done; pull "$H/library/python:3.12-slim"
echo "  wall $(wall "$t")s"; kill "$a" "$b"; summ /tmp/reg.warm "reg(ghcr) warm"; summ /tmp/hub.warm "reghub warm"
rmi_all

say "4 parallel cold pulls (the set that hung through zot)"
a=$(start_s reg /tmp/reg.par); t=$(date +%s.%N); pids=()
for i in "${SET2[@]}"; do pull "$G/$i" & pids+=($!); done
wait "${pids[@]}"
echo "  wall $(wall "$t")s"; kill "$a"; summ /tmp/reg.par "reg(ghcr) 4x par"
rmi_all

say "idle 30s after load"
a=$(start_s reg /tmp/reg.after); b=$(start_s reghub /tmp/hub.after); sleep 30; kill "$a" "$b"
summ /tmp/reg.after "reg(ghcr) idle"; summ /tmp/hub.after "reghub idle"
echo "  storage: ghcr $(du -sh /srv/r-ghcr | cut -f1), hub $(du -sh /srv/r-hub | cut -f1)"
docker rm -f reg reghub >/dev/null
say "DONE"
