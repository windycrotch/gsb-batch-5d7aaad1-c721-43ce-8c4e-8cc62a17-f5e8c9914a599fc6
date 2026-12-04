#!/bin/bash
# Private GHCR artifact through the PRODUCTION registry cache on bbb-invoices,
# from throwaway runner containers (same image, network and firewall as CI),
# registered with the cache over its control socket like the daemon does.
# Credentials go the way a job's would: `docker login ghcr.io` inside the
# runner -> docker-credential-gha relays them to the cache for that runner.
# Runs as root on the host. Env: PATFILE (0600 file: ghcr PAT), REF
# (ghcr.io/<repo>:<tag>), IMG (runner image), OUT (results file).
set -u
PATFILE=${PATFILE:?}; REF=${REF:?}; IMG=${IMG:-bbb-gha-runner:0.3.0}; OUT=${OUT:?}
SOCK=/run/gha-registry-cache/control.sock; GW=10.213.0.1:5500; USERNAME=dit-darius
exec >>"$OUT" 2>&1
res() { echo "RESULT $*"; }
repo=${REF#ghcr.io/}; tag=${repo##*:}; repo=${repo%:*}
ctl() { curl -s --unix-socket "$SOCK" "$@"; }
stat_() { ctl http://c/stats | python3 -c "import json,sys;print(json.load(sys.stdin)['$1'])"; }
CS=(); TOKS=()
cleanup() {
  for c in "${CS[@]}"; do docker rm -f "$c" >/dev/null 2>&1; done
  for t in "${TOKS[@]}"; do ctl -X DELETE "http://c/runners/$t" -o /dev/null; done
  echo "cleanup: containers=$(docker ps -aq --filter label=gha-ghcrtest=1 | wc -l)"
}
trap cleanup EXIT
start_runner() { # <name>: sets TOK and CID
  TOK=$(head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')
  ctl -X PUT "http://c/runners/$TOK" -o /dev/null; TOKS+=("$TOK")
  CID=$(docker run -d --label gha-ghcrtest=1 --name "gha-ghcrtest-$1" --runtime sysbox-runc --network gha-ci \
    -e GHA_REGISTRY_CACHE_URL="http://$GW" -e GHA_REGISTRY_CACHE_TOKEN="$TOK" -e GHA_REGISTRY_CACHE_REGISTRIES=ghcr.io \
    -e GHA_GATEWAY_URL="http://$GW" -e GHA_GATEWAY_TOKEN="$TOK" -e GHA_GATEWAY_REGISTRIES=ghcr.io \
    --entrypoint bash "$IMG" -c '/usr/local/bin/gha-registries render >/dev/null 2>&1; (dockerd --group docker >/var/log/dockerd.log 2>&1 &); sleep 900')
  CS+=("$CID")
  for _ in $(seq 30); do docker exec "$CID" docker info >/dev/null 2>&1 && break; sleep 1; done
}
login() { # docker login as the runner user (credsStore gha relays it to the cache)
  docker exec -i -u runner "$CID" docker login ghcr.io -u "$USERNAME" --password-stdin <"$PATFILE" 2>&1 | tail -1
}
# what a job does: plain `docker pull ghcr.io/...`; containerd's hosts.toml
# (rendered by gha-registries) sends it through the cache with this runner's
# token. The artifact is a Helm chart (no runnable image), so Docker fetches
# manifest + config and then refuses to unpack the chart layer: we check
# that the manifest resolved (digest printed) rather than a full unpack.
hpull() {
  docker exec -u runner "$CID" sh -c "docker pull $REF 2>&1 | tail -3"
}
ok() { grep -qE "sha256:[0-9a-f]{64}|encountered unknown type application/vnd.cncf.helm|not a valid" <<<"$1" && ! grep -qiE "unauthorized|denied|not found" <<<"$1"; }
echo "--- $(date +%T) target $REF (repo=$repo tag=$tag)"
up0=$(stat_ bytesUpstream)

start_runner a; echo "runner A: $(login)"
out=$(hpull); echo "$out" | sed 's/^/  A: /'
ok "$out" && res "1: runner A (docker login, relayed) resolves the private artifact through the cache" || res "1: FAIL"
up1=$(stat_ bytesUpstream); hit1=$(stat_ blobHits); mh1=$(stat_ manifestHits)

start_runner b; echo "runner B: $(login)"
out=$(hpull); echo "$out" | sed 's/^/  B: /'
up2=$(stat_ bytesUpstream); hit2=$(stat_ blobHits); mh2=$(stat_ manifestHits)
echo "  B counters: upstream bytes $up1 -> $up2, manifest hits $mh1 -> $mh2, blob hits $hit1 -> $hit2"
ok "$out" && [ "$up2" = "$up1" ] && [ "$hit2" -gt "$hit1" ] \
  && res "2: runner B served from cache (upstream bytes unchanged, blob hits $hit1 -> $hit2)" \
  || res "2: FAIL (upstream $up1 -> $up2, hits $hit1 -> $hit2)"

start_runner c   # no docker login
out=$(hpull); echo "$out" | sed 's/^/  C: /'
ok "$out" && res "3: FAIL (runner without credentials got the private chart)" \
  || res "3: runner C without credentials refused although the chart is cached ($(echo "$out" | grep -oE '(401|403|404|unauthorized|denied|not found)' | head -1))"

echo "routing in runner A: $(docker exec "${CS[0]}" gha-registries show 2>&1 | tr '\n' ';')"
echo "stats: upstream $up0 -> $(stat_ bytesUpstream), fromCache=$(stat_ bytesFromCache), refused=$(stat_ refused), objects=$(stat_ objects)"
echo DONE
