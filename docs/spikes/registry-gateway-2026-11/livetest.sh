#!/bin/bash
# GHA-006 live test of the REAL implementation (not the spike prototype):
#   - gha-scaleset gateway (binary under test) as an unprivileged user,
#     scratch dir/ports, cap 300MiB to force eviction
#   - runners = real containers of the runner image under test, started with
#     the env the daemon sets (GHA_GATEWAY_URL/TOKEN/REGISTRIES); the image's
#     entrypoint is replaced by `gha-registries render` + dockerd (no JIT).
#   - private registry: Basic-auth fake (front.py) + optional real GHCR token
# Runs on the host as root. Env: BIN, IMG, SPIKE (dir with front.py,
# build-private.sh, crane), SEC (optional ghcr.user/ghcr.token), OUT.
set -u
BIN=${BIN:?gha-scaleset binary}; IMG=${IMG:?runner image}; SPIKE=${SPIKE:?}; SEC=${SEC:-/nonexistent}; OUT=${OUT:?}
W=/tmp/gw-live/work; GWIP=10.213.0.1; PORT=15500; NET=gha-ci; LBL=gha-gwlive=1; T=240
exec >>"$OUT/live.out" 2>&1
say() { echo; echo "== $(date +%H:%M:%S) $*"; }
res() { echo "RESULT $*"; }
kill_exact() { local p; for p in $(pgrep -f "^$1"); do [ "$p" != $$ ] && kill "$p" 2>/dev/null; done; }
cleanup() {
  docker ps -aq --filter label=$LBL | xargs -r docker rm -f >/dev/null
  kill_exact "$BIN gateway "; kill_exact "python3 $W/front.py "
  for p in 15100 $PORT; do while iptables -D GHA-CI-IN -d $GWIP -p tcp --dport $p -j RETURN 2>/dev/null; do :; done; done
  echo "cleanup: containers=$(docker ps -aq --filter label=$LBL | wc -l)"
}
if [ "$(docker ps -aq --filter label=$LBL | wc -l)" != 0 ]; then echo "leftovers; abort"; exit 1; fi
trap cleanup EXIT
rm -rf "$W"; mkdir -p "$W/cache"; chown nobody:nogroup "$W/cache"; chmod 700 "$W/cache"
for p in 15100 $PORT; do iptables -I GHA-CI-IN 1 -d $GWIP -p tcp --dport $p -j RETURN; done

# fake private registry
timeout 120 docker run -d --label $LBL --name gwlive-backend --network host -e REGISTRY_HTTP_ADDR=127.0.0.1:15101 registry:3 >/dev/null
for _ in $(seq 40); do curl -fs -o /dev/null http://127.0.0.1:15101/v2/ && break; sleep 0.5; done
cp "$SPIKE/front.py" "$W/front.py"; python3 "$W/front.py" $GWIP 15100 127.0.0.1:15101 &
PRIV=$GWIP:15100
docker run -d --label $LBL --name gwlive-builder --runtime sysbox-runc --network $NET -e PRIV=$PRIV -v "$SPIKE:/spike:ro" --entrypoint sleep "$IMG" 900 >/dev/null
docker exec gwlive-builder bash /spike/build-private.sh >/dev/null 2>&1 && echo "private image pushed" || echo "PRIVATE PUSH FAILED"
docker rm -f gwlive-builder >/dev/null

# gateway under test, as nobody
cat >"$W/gw.yaml" <<EOF
url: https://github.com/bigbadbyte
app: {clientID: Iv1.x, installationID: 1, privateKeyFile: /nonexistent/app.pem}
gateway:
  enabled: true
  listen: "$GWIP:$PORT"
  control: $W/ctl/control.sock
  dir: $W/cache
  storage: {limit: 300MiB, cap: hard}
  eviction: {strategy: lru, highWater: 90, lowWater: 50, sweepInterval: 10s}
runner: {registries: [docker.io, ghcr.io, "$PRIV"]}
EOF
mkdir -p "$W/ctl"; chown nobody:nogroup "$W/ctl"; chmod 711 "$W" ; chmod 644 "$W/gw.yaml"
# the fake registry speaks http: the gateway reaches it as an insecure registry
# only because it's an RFC1918 address (go-containerregistry default)
setpriv --reuid=nobody --regid=nogroup --clear-groups "$BIN" gateway -config "$W/gw.yaml" >"$W/gw.log" 2>&1 &
for _ in $(seq 40); do [ -S "$W/ctl/control.sock" ] && curl -fs -o /dev/null "http://$GWIP:$PORT/v2/" && break; sleep 0.3; done
echo "gateway runs as: $(ps -o user= -p "$(pgrep -f "^$BIN gateway " | head -1)")"
head -3 "$W/gw.log" | cut -c1-200
ctl() { curl -s --unix-socket "$W/ctl/control.sock" "$@"; }
stat_() { ctl http://gw/stats | python3 -c "import sys,json; d=json.load(sys.stdin); print(d.get('$1',0))"; }

mkrunner() { # <name> -> token
  local tok; tok=$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=')
  ctl -X PUT "http://gw/runners/$tok" -o /dev/null
  docker run -d --label $LBL --name "$1" --runtime sysbox-runc --network $NET \
    -e GHA_GATEWAY_URL="http://$GWIP:$PORT" -e GHA_GATEWAY_TOKEN="$tok" -e GHA_GATEWAY_REGISTRIES="docker.io,ghcr.io,$PRIV" \
    --entrypoint bash "$IMG" -c "echo '{\"insecure-registries\":[\"$PRIV\"]}' >/etc/docker/daemon.json; gha-registries render && (dockerd --group docker >/var/log/dockerd.log 2>&1 &) && sleep infinity" >/dev/null
  for _ in $(seq 60); do docker exec "$1" docker info >/dev/null 2>&1 && break; sleep 0.5; done
  echo "$tok"
}
asr() { local n=$1; shift; docker exec -u runner -e HOME=/home/runner "$n" bash -c "$*"; }
pull() { local t0 rc; t0=$(date +%s); asr "$1" "timeout $T docker pull -q $2" >/dev/null 2>&1; rc=$?; echo "    $1 pull $2 -> rc=$rc ($(( $(date +%s)-t0 ))s)"; return $rc; }
TA=$(mkrunner rA); TB=$(mkrunner rB)
echo "runners: $(docker ps --filter label=$LBL --format '{{.Names}}' | grep -c '^r')  registered: $(stat_ runners)"
asr rA "gha-registries show; ls -la ~/.config/gha/gateway.env ~/.docker/config.json | cut -c1-10; env | grep -c GHA_GATEWAY_TOKEN || true"

say "1. job login relayed by docker-credential-gha (from the image)"
asr rA "echo p | docker login -u u --password-stdin $PRIV >/dev/null 2>&1; echo login-rc=\$?"
grep -q "relayed POST /_gha/creds" <(asr rA "cat ~/.docker/gha-credstore.log") && res "1: login relayed" || res "1: NOT relayed"

say "2. private image: A pulls twice (2nd from cache)"
pull rA "$PRIV/priv/app:1"; asr rA "docker run --rm $PRIV/priv/app:1 cat /marker"
asr rA "docker rmi -f $PRIV/priv/app:1 >/dev/null; docker image prune -af >/dev/null"
h1=$(stat_ blobHits); pull rA "$PRIV/priv/app:1"; h2=$(stat_ blobHits)
[ "$h2" -gt "$h1" ] && res "2: private image from cache ($((h2-h1)) blob hits)" || res "2: NOT from cache"

say "3. B without creds: refused, incl. cached blob by digest"
pull rB "$PRIV/priv/app:1" && res "3: B GOT PRIVATE IMAGE (BAD)" || res "3: B refused (good)"
DG=$(ls "$W/cache/blobs/sha256" | head -1)
code=$(docker exec rB curl -s -o /dev/null -w '%{http_code}' "http://$GWIP:$PORT/v2/r/$TB/$PRIV/priv/app/blobs/sha256:$DG")
[ "$code" = 200 ] && res "3b: B GOT CACHED BLOB (BAD)" || res "3b: cached blob refused to B ($code)"

say "4. public images, plain names (docker.io) and ghcr, A then B"
pull rA busybox:1.36; pull rA ghcr.io/containerd/busybox:1.36
h1=$(stat_ blobHits); pull rB busybox:1.36; pull rB ghcr.io/containerd/busybox:1.36; h2=$(stat_ blobHits)
[ "$h2" -gt "$h1" ] && res "4: B served public images from cache ($((h2-h1)) hits)" || res "4: B NOT from cache"

say "5. docker build FROM private + buildx with the image's buildkitd.toml"
asr rA "mkdir -p /tmp/b && printf 'FROM $PRIV/priv/app:1\nRUN cat /marker\n' >/tmp/b/Dockerfile; docker rmi -f $PRIV/priv/app:1 >/dev/null 2>&1; docker builder prune -af >/dev/null; timeout $T docker build -q /tmp/b >/dev/null 2>&1; echo build-rc=\$?"
asr rA "docker buildx create --name bx --driver docker-container --driver-opt network=host --buildkitd-config /etc/gha-scaleset/buildkitd.toml >/dev/null 2>&1 && timeout 400 docker buildx build --builder bx -q /tmp/b >/dev/null 2>&1; echo buildx-rc=\$?; docker buildx rm bx >/dev/null 2>&1"

say "6. per-job bypass: sudo gha-registries off"
asr rA "sudo -n gha-registries off >/dev/null; gha-registries show | head -2"
m0=$(stat_ upstreamHEAD); asr rA "docker rmi -f busybox:1.36 >/dev/null 2>&1"; pull rA busybox:1.36; m1=$(stat_ upstreamHEAD)
[ "$m1" = "$m0" ] && res "6: bypass works (gateway not asked)" || res "6: gateway still used after off"
asr rA "sudo -n gha-registries on >/dev/null"

say "7. gateway down: private pull falls back with job creds"
kill_exact "$BIN gateway "; sleep 1
asr rA "docker rmi -f $PRIV/priv/app:1 >/dev/null 2>&1; docker image prune -af >/dev/null"
pull rA "$PRIV/priv/app:1" && res "7: fallback worked" || res "7: FAILED with gateway down"
asr rA "echo p | docker login -u u --password-stdin $PRIV >/dev/null 2>&1; echo login-gw-down-rc=\$?"
setpriv --reuid=nobody --regid=nogroup --clear-groups "$BIN" gateway -config "$W/gw.yaml" >>"$W/gw.log" 2>&1 &
for _ in $(seq 40); do [ -S "$W/ctl/control.sock" ] && curl -fs -o /dev/null "http://$GWIP:$PORT/v2/" && break; sleep 0.3; done
ctl -X PUT -d "[\"$TA\",\"$TB\"]" http://gw/runners -o /dev/null
echo "    restarted; cache index rebuilt: objects=$(stat_ objects) used=$(stat_ usedBytes)"

say "8. real private GHCR image"
if [ -s "$SEC/ghcr.token" ]; then
  docker exec -i rA sh -c 'umask 077; mkdir -p /home/runner/.sec; cat >/home/runner/.sec/u' <"$SEC/ghcr.user"
  docker exec -i rA sh -c 'umask 077; cat >/home/runner/.sec/t' <"$SEC/ghcr.token"; docker exec rA chown -R runner:runner /home/runner/.sec
  asr rA "docker login ghcr.io -u \$(cat ~/.sec/u) --password-stdin <~/.sec/t >/dev/null 2>&1; echo login-rc=\$?; rm -rf ~/.sec"
  pull rA ghcr.io/bigbadbyte/lib-devops/devops-tools:0.1.2 && res "8a: real private GHCR image through gateway"
  pull rB ghcr.io/bigbadbyte/lib-devops/devops-tools:0.1.2 && res "8: B GOT REAL PRIVATE IMAGE (BAD)" || res "8: B refused (good)"
  asr rA "docker logout ghcr.io >/dev/null 2>&1"
else echo "    skipped (no token)"; fi

say "9. eviction under the 300MiB cap"
sleep 25
echo "    used=$(stat_ usedBytes) limit=$(stat_ limitBytes) notStored=$(stat_ notStored)"
grep -E "cache sweep|limit" "$W/gw.log" | cut -c1-200 | tail -3
u=$(stat_ usedBytes); l=$(stat_ limitBytes)
[ "$u" -le "$l" ] && res "9: cache within limit ($u <= $l)" || res "9: OVER LIMIT"

say "10. secrets hygiene + runner unregister"
P=$(cat "$SEC/ghcr.token" 2>/dev/null); leak=0
[ -n "$P" ] && grep -rqF "$P" "$W/gw.log" "$W/cache" && leak=1
grep -qiE '"secret"|password' "$W/gw.log" && leak=1
[ $leak = 0 ] && res "10: no secrets in gateway log/cache" || res "10: SECRET FOUND"
ctl -X DELETE "http://gw/runners/$TA" -o /dev/null
code=$(docker exec rA curl -s -o /dev/null -w '%{http_code}' "http://$GWIP:$PORT/v2/r/$TA/ghcr.io/containerd/busybox/manifests/1.36")
res "10b: unregistered runner -> $code"
say DONE
