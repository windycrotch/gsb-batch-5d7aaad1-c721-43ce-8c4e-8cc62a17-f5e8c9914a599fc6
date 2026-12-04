#!/bin/bash
# GHA-006 registry gateway spike.
#
# Runs ON THE HOST (bbb-invoices) as root, in a scratch area only:
#   - fake private registry: Basic-auth front (python, $GWIP:15100) over an
#     open registry:3 backend (127.0.0.1:15101), image built in a throwaway
#     Sysbox helper (no builds on the host)
#   - the gateway prototype as a host process on $GWIP:15500 (cache in $W)
#   - two job runners A and B: real Sysbox containers from the runner image on
#     the gha-ci network, configured the way the entrypoint would (hosts.toml
#     per registry -> gateway path with the runner token, credsStore=gha)
# Adds INPUT accepts for its two test ports on the gha-ci bridge and removes
# them (and every container it started) on exit.
#
# Env: SPIKE=dir with gateway + docker-credential-gha, SEC=dir with optional
# ghcr.user/ghcr.token, OUT=dir for gw.out, IMG=runner image.
# Never prints secrets.
set -u
SPIKE=${SPIKE:-/tmp/gwspike/spike}
SEC=${SEC:-/tmp/gwspike/sec}
OUT=${OUT:-/tmp/gwspike/out}
IMG=${IMG:-bbb-gha-runner:0.2.1}
W=/tmp/gwspike/work
GWIP=10.213.0.1
NET=gha-ci
LBL=gha-gwspike=1
T=180
exec >>"$OUT/gw.out" 2>&1
say() { echo; echo "== $(date +%H:%M:%S) $*"; }
res() { echo "RESULT $*"; }

# kill processes whose command line STARTS with $1 (never matches our own shell)
kill_exact() { local p; for p in $(pgrep -f "^$1"); do [ "$p" != $$ ] && kill "$p" 2>/dev/null; done; }
cleanup() {
  docker ps -aq --filter label=$LBL | xargs -r docker rm -f >/dev/null
  kill_exact "$SPIKE/gateway "; kill_exact "python3 $W/front.py "
  for p in 15100 15500; do
    while iptables -D GHA-CI-IN -d $GWIP -p tcp --dport $p -j RETURN 2>/dev/null; do :; done
  done
  echo "cleanup done: containers=$(docker ps -aq --filter label=$LBL | wc -l)"
}
if [ "$(docker ps -aq --filter label=$LBL | wc -l)" != 0 ] || pgrep -f "^$SPIKE/gateway " >/dev/null; then
  echo "leftovers from a previous run; clean up first"; exit 1
fi
trap cleanup EXIT
mkdir -p "$W"
for p in 15100 15500; do iptables -I GHA-CI-IN 1 -d $GWIP -p tcp --dport $p -j RETURN; done
echo "host docker $(docker info -f '{{.ServerVersion}}'), job image $IMG, gateway ip $GWIP"

# --- fake private registry -------------------------------------------------
timeout 120 docker run -d --label $LBL --name gwspike-backend --network host \
  -e REGISTRY_HTTP_ADDR=127.0.0.1:15101 registry:3 >/dev/null
for _ in $(seq 40); do curl -fs -o /dev/null http://127.0.0.1:15101/v2/ && break; sleep 0.5; done
cp "$SPIKE/front.py" "$W/front.py"
python3 "$W/front.py" "$GWIP" 15100 127.0.0.1:15101 &
PRIV="$GWIP:15100"
# builder on gha-ci (Sysbox can't use host networking); pushes through the
# Basic-auth front with u:p, i.e. the same path a job would use.
docker run -d --label $LBL --name gwspike-builder --runtime sysbox-runc --network $NET \
  -e PRIV="$GWIP:15100" -v "$SPIKE:/spike:ro" --entrypoint sleep "$IMG" 900 >/dev/null
docker exec gwspike-builder bash /spike/build-private.sh && echo "fake private registry: priv/app:1 pushed (requires u:p)" || echo "PRIVATE IMAGE PUSH FAILED"
docker rm -f gwspike-builder >/dev/null
echo "private front without auth: $(curl -s -o /dev/null -w '%{http_code}' "http://$PRIV/v2/priv/app/manifests/1")"

# --- gateway ---------------------------------------------------------------
GW_ADMIN_TOKEN=admin-$RANDOM$RANDOM
export GW_ADMIN_TOKEN
rm -rf "$W/cache"; mkdir -p "$W/cache"
start_gw() {
  "$SPIKE/gateway" -listen $GWIP:15500 -dir "$W/cache" -insecure "$PRIV" >>"$W/gw.log" 2>&1 &
  for _ in $(seq 40); do curl -fs -o /dev/null http://$GWIP:15500/v2/ && break; sleep 0.3; done
}
start_gw
GW="http://$GWIP:15500"
reg_runner() { curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $GW_ADMIN_TOKEN" -d "{\"token\":\"$1\"}" "$GW/_gw/runners"; }
stats() { curl -s -H "Authorization: Bearer $GW_ADMIN_TOKEN" "$GW/_gw/stats"; }
gwsaw() { grep -cE "$1" "$W/gw.log"; }
TA=tokA$RANDOM$RANDOM
TB=tokB$RANDOM$RANDOM
echo "register runners: A=$(reg_runner $TA) B=$(reg_runner $TB)"

# --- job runners -----------------------------------------------------------
mkjob() { # <name> <token>
  docker run -d --label $LBL --name "$1" --runtime sysbox-runc --network $NET \
    -e GHA_GATEWAY_URL="$GW" -e GHA_GATEWAY_TOKEN="$2" -e PRIV="$PRIV" \
    -v "$SPIKE:/spike:ro" --entrypoint sleep "$IMG" 2400 >/dev/null
  docker exec "$1" bash /spike/job-setup.sh
}
# The entrypoint writes the gateway URL/token to a file only the runner user
# can read; the credential helper reads it from there (spike finding: the job
# can't read /proc/1/environ, and the helper isn't given the runner's env by
# every caller).
asrunner() { local n=$1; shift; docker exec -u runner -e HOME=/home/runner "$n" bash -c "$*"; }
pull() { local t0 rc; t0=$(date +%s); asrunner "$1" "timeout $T docker pull -q $2" >/dev/null 2>&1; rc=$?
  echo "    $1 pull $2 -> rc=$rc ($(( $(date +%s)-t0 ))s)"; return $rc; }
mkjob jobA "$TA"
mkjob jobB "$TB"
echo "job runners up: $(docker ps --filter label=$LBL --format '{{.Names}}' | grep -c '^job')"

say "1. credential relay: docker login (CLI) in job A"
asrunner jobA "echo p | docker login -u u --password-stdin $PRIV >/dev/null 2>&1; echo login-rc=\$?"
asrunner jobA "tail -2 ~/.docker/gha-credstore.json.log"
[ "$(gwsaw "credentials relayed.*registry=$PRIV")" -ge 1 ] && res "1: docker login relayed to gateway" || res "1: NOT relayed"

say "2. private image via gateway, job A (has creds)"
pull jobA "$PRIV/priv/app:1"
asrunner jobA "docker run --rm $PRIV/priv/app:1 cat /marker"
echo "    stats: $(stats)"
asrunner jobA "docker rmi -f $PRIV/priv/app:1 >/dev/null; docker image prune -af >/dev/null"
h1=$(stats | python3 -c 'import sys,json;print(json.load(sys.stdin)["blobHits"])')
pull jobA "$PRIV/priv/app:1"
h2=$(stats | python3 -c 'import sys,json;print(json.load(sys.stdin)["blobHits"])')
echo "    after 2nd pull: $(stats)"
[ "$h2" -gt "$h1" ] && res "2: private image served from cache on 2nd pull ($((h2-h1)) blob hits)" || res "2: private blobs NOT served from cache"

say "3. job B (no creds) pulls the same private image"
pull jobB "$PRIV/priv/app:1" && res "3: B GOT THE PRIVATE IMAGE (BAD)" || res "3: B refused (good)"
grep -E "manifest refused" "$W/gw.log" | tail -1 | cut -c1-200
say "3b. job B requests a cached private blob directly by digest"
DG=$(ls "$W/cache/blobs" | head -1)
code=$(docker exec jobB curl -s -o /dev/null -w '%{http_code}' "$GW/v2/r/$TB/$PRIV/priv/app/blobs/sha256:$DG")
[ "$code" = 200 ] && res "3b: B GOT A CACHED PRIVATE BLOB (BAD)" || res "3b: cached blob refused to B ($code)"
code=$(docker exec jobB curl -s -o /dev/null -w '%{http_code}' "$GW/v2/r/not-a-runner/$PRIV/priv/app/blobs/sha256:$DG")
res "3c: unknown runner token -> $code"

say "4. public image (ghcr, anonymous): A then B"
pull jobA ghcr.io/containerd/busybox:1.36; echo "    after A: $(stats)"
pull jobB ghcr.io/containerd/busybox:1.36; echo "    after B: $(stats)  (B: own anonymous manifest check, blobs from cache)"

say "5. docker build FROM private (default builder), job A"
asrunner jobA "mkdir -p /tmp/b && printf 'FROM $PRIV/priv/app:1\nRUN cat /marker\n' >/tmp/b/Dockerfile && docker rmi -f $PRIV/priv/app:1 >/dev/null 2>&1; docker builder prune -af >/dev/null; timeout $T docker build -q /tmp/b >/dev/null 2>&1; echo build-rc=\$?"
say "5b. buildx docker-container + buildkitd.toml mirror with path"
asrunner jobA "bash /spike/buildx.sh"
echo "    gateway manifest lines for priv/app: $(gwsaw 'manifest .*repo=priv/app')"

say "6. runner-style login (docker --config <dir> login, as for container:/services:)"
before=$(gwsaw "credentials relayed")
asrunner jobA "d=\$(mktemp -d); echo '{\"credsStore\":\"gha\"}' > \$d/config.json; echo p | docker --config \$d login $PRIV -u u --password-stdin >/dev/null 2>&1; echo rc=\$?"
[ "$(gwsaw "credentials relayed")" -gt "$before" ] && res "6: runner-style login relayed" || res "6: runner-style login NOT relayed"

say "7. gateway down: job A must fall back to upstream with its own creds"
kill_exact "$SPIKE/gateway "; sleep 1
asrunner jobA "docker rmi -f $PRIV/priv/app:1 >/dev/null 2>&1; docker image prune -af >/dev/null"
pull jobA "$PRIV/priv/app:1" && res "7: fallback worked with gateway down" || res "7: pull FAILED with gateway down"
asrunner jobA "echo p | docker login -u u --password-stdin $PRIV >/dev/null 2>&1; echo login-with-gateway-down-rc=\$?"
start_gw; reg_runner $TA >/dev/null; reg_runner $TB >/dev/null

say "8. real private GHCR image ghcr.io/bigbadbyte/lib-devops/devops-tools"
if [ -s "$SEC/ghcr.token" ]; then
  # hand the token to the job the way a GitHub secret would arrive: only to that job
  docker exec -i jobA sh -c 'umask 077; mkdir -p /home/runner/.sec; cat >/home/runner/.sec/ghcr.user' <"$SEC/ghcr.user"
  docker exec -i jobA sh -c 'umask 077; cat >/home/runner/.sec/ghcr.token' <"$SEC/ghcr.token"
  docker exec jobA sh -c 'chown -R runner:runner /home/runner/.sec'
  asrunner jobA "docker login ghcr.io -u \$(cat ~/.sec/ghcr.user) --password-stdin <~/.sec/ghcr.token >/dev/null 2>&1; echo login-rc=\$?"
  TAG=0.1.2
  s0=$(stats); pull jobA "ghcr.io/bigbadbyte/lib-devops/devops-tools:$TAG" && res "8a: real private GHCR image pulled through gateway"; s1=$(stats)
  asrunner jobA "docker rmi -f ghcr.io/bigbadbyte/lib-devops/devops-tools:$TAG >/dev/null; docker image prune -af >/dev/null"
  h1=$(echo "$s1" | python3 -c 'import sys,json;print(json.load(sys.stdin)["blobHits"])')
  pull jobA "ghcr.io/bigbadbyte/lib-devops/devops-tools:$TAG"; s2=$(stats)
  h2=$(echo "$s2" | python3 -c 'import sys,json;print(json.load(sys.stdin)["blobHits"])')
  [ "$h2" -gt "$h1" ] && res "8b: 2nd pull served from cache ($((h2-h1)) blob hits)" || res "8b: 2nd pull NOT from cache"
  echo "    stats start $s0"; echo "          1st   $s1"; echo "          2nd   $s2"
  pull jobB "ghcr.io/bigbadbyte/lib-devops/devops-tools:$TAG" && res "8: B (no creds) GOT REAL PRIVATE IMAGE (BAD)" || res "8: B refused for real private GHCR image (good)"
  asrunner jobA "docker logout ghcr.io >/dev/null 2>&1; rm -rf ~/.sec"
else
  echo "    skipped (no ghcr.token)"
fi

say "9. secrets hygiene"
P=$(cat "$SEC/ghcr.token" 2>/dev/null)
leak=0
[ -n "$P" ] && grep -rqF "$P" "$W/gw.log" "$W/cache" && leak=1
grep -qE '"secret"|[Pp]assword' "$W/gw.log" && leak=1
[ $leak = 0 ] && res "9: no secrets in gateway log or cache" || res "9: SECRET FOUND in gateway log/cache"
echo "    cache: $(du -sh "$W/cache" | cut -f1), blobs $(ls "$W/cache/blobs" | wc -l)"
say "DONE"
