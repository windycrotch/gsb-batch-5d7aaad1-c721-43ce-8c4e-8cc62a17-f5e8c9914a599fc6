#!/bin/bash
# GHA-010 live check on bbb-invoices: a SCRATCH registry cache (own dir,
# port 15580, control socket, user) with rules, real pulls of public images
# from Docker Hub via a throwaway runner, then sweeps with a short TTL.
# Prod cache/daemon untouched. Run as root. Env: BIN, OUT.
set -u
BIN=${BIN:?}; OUT=${OUT:?}
W=/tmp/gha-rules; U=gha-rulestest; PORT=15580; GW=10.213.0.1
exec >>"$OUT" 2>&1
res() { echo "RESULT $*"; }
CPID=; RC=
cleanup() {
  [ -n "$RC" ] && docker rm -f "$RC" >/dev/null 2>&1
  [ -n "$CPID" ] && kill "$CPID" 2>/dev/null; sleep 1
  iptables -w -D GHA-CI-IN -d $GW/32 -p tcp --dport $PORT -j RETURN 2>/dev/null
  rm -rf "$W"; userdel "$U" 2>/dev/null
  echo "cleanup: dir=$(ls -d $W 2>/dev/null | wc -l) rule=$(iptables -w -S GHA-CI-IN | grep -c $PORT) user=$(id $U >/dev/null 2>&1 && echo yes || echo no)"
}
trap cleanup EXIT
id "$U" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$U"
mkdir -p "$W/cache" "$W/ctl"; chown -R "$U:$U" "$W"; chmod 755 "$W"
cfg() { # <sweepInterval> <defaultMaxAge> [limit]
  cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
token: x
runner: {registries: [docker.io]}
registryCache:
  enabled: true
  listen: "$GW:$PORT"
  control: $W/ctl/c.sock
  dir: $W/cache
  storage: {limit: ${3:-2GiB}, cap: soft}
  eviction: {sweepInterval: $1, maxAge: $2, exclude: ['^docker\\.io/library/alpine\$']}
  rules:
    - {match: '^docker\\.io/library/busybox\$', eviction: {maxAge: 20s}}
    - {match: '^docker\\.io/library/hello-world\$', cache: false}
    - {match: '^docker\\.io/library/debian\$', eviction: {pin: true}}
EOF
  chmod 644 "$W/c.yaml"
}
TOK=
start() {
  setpriv --reuid="$U" --regid="$U" --clear-groups "$BIN" registry-cache -config "$W/c.yaml" >>"$W/cache.log" 2>&1 &
  CPID=$!
  for _ in $(seq 40); do [ -S "$W/ctl/c.sock" ] && break; sleep 0.25; done
  # tokens live in memory; the daemon re-registers them after a cache
  # restart (sync loop). This scratch test has no daemon: do it here.
  [ -n "$TOK" ] && curl -s --unix-socket "$W/ctl/c.sock" -X PUT "http://c/runners/$TOK" -o /dev/null
  true
}
stop() { kill "$CPID"; for _ in $(seq 40); do kill -0 "$CPID" 2>/dev/null || break; sleep 0.25; done; CPID=; }
ctl() { curl -s --unix-socket "$W/ctl/c.sock" "$@"; }
files() { find "$W/cache/blobs" "$W/cache/manifests" -type f -not -name '*.type' | wc -l; }
repo_files() { # objects whose meta lists repo $1 (after a save)
  python3 -c "import json,sys;m=json.load(open('$W/cache/meta.json'));print(sum(1 for v in m.values() if '$1' in v.get('repos',[])))" 2>/dev/null || echo 0
}

iptables -w -I GHA-CI-IN 1 -d $GW/32 -p tcp --dport $PORT -j RETURN
TOK=rulestest$(head -c 12 /dev/urandom | base64 | tr '+/' '-_' | tr -d =)
cfg 10s 720h; start
RC=$(docker run -d --label gha-probe=1 --runtime sysbox-runc --network gha-ci \
  -e GHA_REGISTRY_CACHE_URL="http://$GW:$PORT" -e GHA_REGISTRY_CACHE_TOKEN="$TOK" -e GHA_REGISTRY_CACHE_REGISTRIES=docker.io \
  --entrypoint bash bbb-gha-runner:0.6.3 -c '/usr/local/bin/gha-registries render >/dev/null; (dockerd >/tmp/d.log 2>&1 &); sleep 900')
for _ in $(seq 60); do docker exec "$RC" docker info >/dev/null 2>&1 && break; sleep 0.5; done
for img in alpine:3.20 busybox:1.36 hello-world:latest debian:12-slim; do
  s=$(date +%s.%N); docker exec "$RC" docker pull -q "$img" >/dev/null 2>&1; echo "pulled $img in $(echo "$(date +%s.%N) - $s" | bc | cut -c1-5)s"
done
echo "stats: $(ctl http://c/stats)"
total=$(files); echo "objects on disk: $total"
stop; start   # restart: meta.json persisted, rules must still match
for r in alpine busybox hello-world debian; do echo "  $r objects: $(repo_files docker.io/library/$r)"; done
[ "$(repo_files docker.io/library/hello-world)" = 0 ] && res "1: cache: false image stored nothing" || res "1: FAIL hello-world stored"
[ "$(repo_files docker.io/library/busybox)" -gt 0 ] && res "2: busybox cached (before its TTL)" || res "2: FAIL busybox not cached"
echo "waiting 35s for busybox's 20s TTL + a 10s sweep"; sleep 35
ctl http://c/stats >/dev/null; stop
bb=$(repo_files docker.io/library/busybox); al=$(repo_files docker.io/library/alpine); de=$(repo_files docker.io/library/debian)
echo "after TTL: busybox=$bb alpine=$al debian=$de objects=$(files) (was $total)"
grep -E "cache sweep" "$W/cache.log" | sed -E 's/^time=[^ ]+ //' | tail -3 | cut -c1-220
[ "$bb" = 0 ] && res "3: busybox (rule maxAge 20s) deleted from disk, manifest + layers" || res "3: FAIL busybox still has $bb objects"
[ "$al" -gt 0 ] && [ "$de" -gt 0 ] && res "4: alpine (exclude) and debian (default 720h / pin) kept" || res "4: FAIL alpine=$al debian=$de"
echo "== size pressure: limit 1MiB, soft cap, everything but pins must go"
# pull an unpinned image this runner's Docker hasn't seen (cached by the
# cache, default rule), so there is something to evict by size
start; docker exec "$RC" docker pull -q traefik/whoami:latest >/dev/null 2>&1; stop
bb_before=$(repo_files docker.io/traefik/whoami)
cfg 10s 720h 1MiB
start; sleep 3; stop   # the start sweep runs with the 1 MiB limit
grep -q 'limit="1.0 MiB"' "$W/cache.log" && echo "limit now 1 MiB" || echo "WARNING: limit not applied"
al=$(repo_files docker.io/library/alpine); de=$(repo_files docker.io/library/debian); bb=$(repo_files docker.io/traefik/whoami)
echo "after full sweep: alpine=$al debian=$de whoami=$bb (was $bb_before) objects=$(files)"
grep -E "cache sweep" "$W/cache.log" | sed -E 's/^time=[^ ]+ //' | tail -1 | cut -c1-220
[ "$al" -gt 0 ] && [ "$de" -gt 0 ] && [ "$bb_before" -gt 0 ] && [ "$bb" = 0 ] \
  && res "5: above the limit, the unpinned image was evicted whole; pinned ones (exclude + pin rule) stayed" \
  || res "5: FAIL alpine=$al debian=$de whoami $bb_before -> $bb"
grep -E 'registry cache rules' "$W/cache.log" | tail -1 | sed -E 's/^time=[^ ]+ //' | cut -c1-260
echo DONE
