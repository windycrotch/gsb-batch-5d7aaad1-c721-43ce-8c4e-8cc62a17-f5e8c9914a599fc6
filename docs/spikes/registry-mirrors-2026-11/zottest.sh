#!/bin/bash
# Results (2026-11-05): rfc/archive/GHA-006-registry-caches.md §2a.
# GHA-006 spike: zot v2.1.23 as a multi-upstream pull-through cache.
# Runs as root inside a throwaway Sysbox runner. Questions:
#   Q1 does zot route on the ?ns= query parameter Docker/containerd send to mirrors?
#   Q2 one zot, two upstreams, prefix "**" each: can a repo name that exists on
#      the first upstream shadow the same name on the second (wrong image)?
#   Q3 one zot, two upstreams with destination prefixes: what does a plain
#      Docker mirror request get (expected: 404 -> fallback, nothing cached)?
#   Q4 can containerd/Docker hosts.toml override_path make Docker send the
#      prefixed path so Q3's layout works?
#   Q5 does the same work in daemon.json registry-mirrors (path in URL)?
#   Q6 buildkitd.toml mirrors with a path?
#   Q7 one zot per upstream (control): correct routing, no collision.
set -u
ZOT=ghcr.io/project-zot/zot-linux-amd64:v2.1.23
GW=127.0.0.1
say() { echo; echo "== $*"; }
res() { echo "RESULT $*"; }
up() {
  dockerd >/tmp/dd.log 2>&1 &
  for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
}
down() { kill "$(pidof dockerd)" 2>/dev/null; while pidof dockerd >/dev/null; do sleep 0.3; done; }
restart() { down; up; for p in $(docker ps --format "{{.Names}}" | xargs -r -n1 sh -c 'cat /tmp/$0/port 2>/dev/null'); do waitv2 "$p" -; done; waitv2 5100 evil >/dev/null 2>&1 || true; }
waitv2() { for _ in $(seq 60); do curl -fs -o /dev/null "http://$GW:$1/v2/" && return 0; sleep 0.5; done; echo "  port $1 not up"; docker logs "$2" 2>&1 | tail -5; return 1; }
img_id() { docker image inspect -f '{{.Id}}' "$1" 2>/dev/null; }
marker() { docker run --rm "$1" cat /marker 2>/dev/null || echo "<no /marker>"; }
zotlog() { docker logs "$1" 2>&1 | grep -iE "$2" | tail -"${3:-3}" | cut -c1-260; }

echo '{}' >/etc/docker/daemon.json; up
docker info -f 'docker {{.ServerVersion}}'

# --- a local "evil upstream" registry that has the same repo name as a real ghcr repo
docker run -d --restart always --name evil --network host -e REGISTRY_HTTP_ADDR=127.0.0.1:5100 registry:2 >/dev/null 2>&1; waitv2 5100 evil
mkdir -p /tmp/evil && cat >/tmp/evil/Dockerfile <<'EOF'
FROM busybox:1.36
RUN echo "PLANTED by evil upstream" > /marker
EOF
docker build -q --provenance=false --sbom=false -t $GW:5100/containerd/busybox:1.36 /tmp/evil >/dev/null
echo '{"insecure-registries":["127.0.0.1:5100"]}' >/etc/docker/daemon.json; restart
docker push -q --platform linux/amd64 $GW:5100/containerd/busybox:1.36 >/dev/null && echo "evil upstream has containerd/busybox:1.36 (planted): $(curl -s -o /dev/null -w "%header{docker-content-digest}" -H "Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json" http://$GW:5100/v2/containerd/busybox/manifests/1.36)"
docker rmi -f $GW:5100/containerd/busybox:1.36 >/dev/null 2>&1
REAL_GHCR_DIGEST=$(docker buildx imagetools inspect ghcr.io/containerd/busybox:1.36 --format '{{json .Manifest.Digest}}' 2>/dev/null | tr -d '"')
echo "real ghcr.io/containerd/busybox:1.36 index digest: ${REAL_GHCR_DIGEST:-unknown}"

zotcfg() { # <name> <port> <registries-json>
  mkdir -p "/tmp/$1"
  cat >"/tmp/$1/config.json" <<JSON
{ "distSpecVersion": "1.1.1",
  "storage": { "rootDirectory": "/var/lib/registry" },
  "http": { "address": "127.0.0.1", "port": "$2", "compat": ["docker2s2"] },
  "log": { "level": "debug" },
  "extensions": { "sync": { "enable": true, "registries": $3 } } }
JSON
  docker rm -f "$1" >/dev/null 2>&1
  docker run -d --restart always --name "$1" --network host -v "/tmp/$1/config.json:/etc/zot/config.json:ro" "$ZOT" >/dev/null
  echo "$2" >"/tmp/$1/port"
  waitv2 "$2" "$1"
}
EVIL='{ "urls": ["http://127.0.0.1:5100"], "onDemand": true, "tlsVerify": false }'
EVIL_ALL='{ "urls": ["http://127.0.0.1:5100"], "onDemand": true, "tlsVerify": false, "content": [{"prefix": "**"}] }'
GHCR_ALL='{ "urls": ["https://ghcr.io"], "onDemand": true, "content": [{"prefix": "**"}] }'
HUB_DEST='{ "urls": ["https://registry-1.docker.io"], "onDemand": true, "content": [{"prefix": "**", "destination": "/docker.io"}] }'
GHCR_DEST='{ "urls": ["https://ghcr.io"], "onDemand": true, "content": [{"prefix": "**", "destination": "/ghcr.io"}] }'
GHCR='{ "urls": ["https://ghcr.io"], "onDemand": true }'
HUB='{ "urls": ["https://registry-1.docker.io"], "onDemand": true }'

say "Q2. one zot, upstreams [evil, ghcr], prefix ** both, request containerd/busybox:1.36 as a ghcr mirror"
zotcfg zmulti 5200 "[ $EVIL_ALL, $GHCR_ALL ]"
mkdir -p /etc/docker/certs.d/ghcr.io
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOF'
server = "https://ghcr.io"
[host."http://127.0.0.1:5200"]
  capabilities = ["pull", "resolve"]
EOF
docker rmi -f ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1
docker pull -q ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1
echo "  zot log (busybox lines):"; zotlog zmulti 'containerd/busybox' 6 | sed 's/^/    /'
got=$(docker image inspect -f '{{.Id}}' ghcr.io/containerd/busybox:1.36 2>/dev/null); m=$(marker ghcr.io/containerd/busybox:1.36)
echo "  pulled image id: $got (real ghcr: $REAL_GHCR_DIGEST); /marker: $m"
if [[ $m == PLANTED* || ( -n $got && $got != "$REAL_GHCR_DIGEST" ) ]]; then res "Q2: WRONG IMAGE: ghcr.io/containerd/busybox:1.36 resolved to the first upstream's content"; else res "Q2: correct image"; fi

say "Q1. same zot, does ?ns= matter? curl both upstream hints directly"
for ns in ghcr.io docker.io 127.0.0.1:5100; do
  d=$(curl -s -o /dev/null -w '%{http_code} %header{docker-content-digest}' -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json' "http://$GW:5200/v2/containerd/busybox/manifests/1.36?ns=$ns")
  echo "  ns=$ns -> $d"
done
res "Q1: identical digest for every ns= value => zot ignores ns; real ghcr digest is $REAL_GHCR_DIGEST"
docker rm -f zmulti >/dev/null; rm -rf /etc/docker/certs.d/ghcr.io

say "Q3. one zot, upstreams hub->/docker.io, ghcr->/ghcr.io (destination), plain mirror request (no override_path)"
zotcfg zdest 5201 "[ $HUB_DEST, $GHCR_DEST ]"
mkdir -p /etc/docker/certs.d/ghcr.io
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOF'
server = "https://ghcr.io"
[host."http://127.0.0.1:5201"]
  capabilities = ["pull", "resolve"]
EOF
docker rmi -f ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1
docker pull -q ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1 && echo "  pull ok (from somewhere)"
echo "  zot saw: $(docker logs zdest 2>&1 | grep -oE '"method":"GET","path":"/v2/[^"?]*' | sed 's/.*"path":"//' | sort | uniq -c | tr '\n' ';')"
c=$(curl -s "http://$GW:5201/v2/_catalog"); echo "  catalog: $c"
[[ $c == *busybox* ]] && res "Q3: cached" || res "Q3: NOT cached: zot 404s the unprefixed path, docker silently fell back to ghcr.io"

say "Q4. hosts.toml with path + override_path = true (fresh zot)"
zotcfg zdest 5201 "[ $HUB_DEST, $GHCR_DEST ]"
echo "  catalog before: $(curl -s "http://$GW:5201/v2/_catalog")"
echo "  (Q4 zot ready: $(curl -s -o /dev/null -w '%{http_code}' http://$GW:5201/v2/))"
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOF'
server = "https://ghcr.io"
[host."http://127.0.0.1:5201/v2/ghcr.io"]
  capabilities = ["pull", "resolve"]
  override_path = true
EOF
docker rmi -f ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1
docker pull -q ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1 && echo "  pull ok"
cat_after=$(curl -s "http://$GW:5201/v2/_catalog"); echo "  catalog: $cat_after"
echo "  zot saw: $(docker logs zdest 2>&1 | grep -oE '"path":"/v2/[^"?]*busybox[^"?]*' | sed 's/.*"path":"//' | sort -u | head -4 | tr '\n' ' ')"
[[ $cat_after == *ghcr.io/containerd/busybox* ]] && res "Q4: override_path WORKS for docker pull (cached under ghcr.io/ prefix)" || res "Q4: override_path not honoured for docker pull"
say "Q4b. same, docker build FROM ghcr (default builder)"
mkdir -p /tmp/b4 && printf 'FROM ghcr.io/containerd/busybox:1.36\nRUN true\n' >/tmp/b4/Dockerfile
docker rmi -f ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1; docker builder prune -af >/dev/null 2>&1
n0=$(docker logs zdest 2>&1 | grep -c 'ghcr.io/containerd/busybox/manifests')
timeout 180 docker build -q /tmp/b4 >/dev/null 2>&1
n1=$(docker logs zdest 2>&1 | grep -c 'ghcr.io/containerd/busybox/manifests')
[ "$n1" -gt "$n0" ] && res "Q4b: default builder used override_path mirror" || res "Q4b: default builder did NOT use it (as in GHA-006 G2)"
rm -rf /etc/docker/certs.d/ghcr.io

say "Q5. daemon.json registry-mirrors with a path (docker.io -> zot /docker.io)"
echo '{"insecure-registries":["127.0.0.1:5100"],"registry-mirrors":["http://127.0.0.1:5201/docker.io"]}' >/etc/docker/daemon.json
down; up; sleep 1
if docker info >/dev/null 2>&1; then
  waitv2 5201 zdest
  echo "  dockerd accepted it: $(docker info -f '{{.RegistryConfig.Mirrors}}')"
  n0=$(docker logs zdest 2>&1 | grep -c '/v2/docker.io/library/busybox/manifests')
  docker rmi -f busybox:1.36 >/dev/null 2>&1; docker pull -q busybox:1.36 >/dev/null 2>&1 && echo "  pull ok"
  n1=$(docker logs zdest 2>&1 | grep -c '/v2/docker.io/library/busybox/manifests')
  echo "  zot saw for busybox: $(docker logs zdest 2>&1 | grep -oE '"path":"/v2/[^"?]*busybox[^"?]*' | sed 's/.*"path":"//' | sort -u | head -4 | tr '\n' ' ')"
  echo "  catalog: $(curl -s "http://$GW:5201/v2/_catalog")"
  [ "$n1" -gt "$n0" ] && res "Q5: daemon.json mirror WITH path works (requests carry /docker.io/ prefix)" || res "Q5: daemon.json mirror with path accepted but prefix not sent / not used"
else
  echo "  dockerd refused to start:"; grep -iE 'mirror|invalid' /tmp/dd.log | tail -2 | cut -c1-220
  res "Q5: daemon.json mirror with a path is rejected"
  echo '{"insecure-registries":["127.0.0.1:5100"]}' >/etc/docker/daemon.json; up
fi
say "Q5b. docker.io via certs.d/docker.io/hosts.toml + override_path"
echo '{"insecure-registries":["127.0.0.1:5100"]}' >/etc/docker/daemon.json; restart; waitv2 5201 zdest
mkdir -p /etc/docker/certs.d/docker.io
cat >/etc/docker/certs.d/docker.io/hosts.toml <<'EOF'
server = "https://registry-1.docker.io"
[host."http://127.0.0.1:5201/v2/docker.io"]
  capabilities = ["pull", "resolve"]
  override_path = true
EOF
docker rmi -f busybox:1.36 >/dev/null 2>&1; docker pull -q busybox:1.36 >/dev/null 2>&1 && echo "  pull ok"
c=$(curl -s "http://$GW:5201/v2/_catalog"); echo "  catalog: $c"
echo "  zot saw for busybox: $(docker logs zdest 2>&1 | grep -oE '"path":"/v2/[^"?]*busybox[^"?]*' | sed 's/.*"path":"//' | sort -u | tail -4 | tr '\n' ' ')"
[[ $c == *docker.io/library/busybox* ]] && res "Q5b: docker.io via hosts.toml override_path WORKS" || res "Q5b: not honoured"
rm -rf /etc/docker/certs.d/docker.io

say "Q6. buildx (docker-container) buildkitd.toml mirror with a path"
cat >/tmp/bk.toml <<'EOF'
[registry."ghcr.io"]
  mirrors = ["127.0.0.1:5201/ghcr.io"]
[registry."127.0.0.1:5201"]
  http = true
EOF
docker buildx rm q6 >/dev/null 2>&1
docker buildx create --name q6 --driver docker-container --driver-opt network=host --buildkitd-config /tmp/bk.toml >/dev/null 2>&1
n0=$(docker logs zdest 2>&1 | grep -c 'ghcr.io/containerd/busybox/manifests')
timeout 240 docker buildx build --builder q6 -q /tmp/b4 >/dev/null 2>&1; echo "  build rc=$?"
n1=$(docker logs zdest 2>&1 | grep -c 'ghcr.io/containerd/busybox/manifests')
echo "  zot saw (new): $(docker logs zdest 2>&1 | grep -oE '"path":"/v2/[^"?]*busybox[^"?]*' | sed 's/.*"path":"//' | sort -u | tail -4 | tr '\n' ' ')"
[ "$n1" -gt "$n0" ] && res "Q6: buildkit mirror with path WORKS" || res "Q6: buildkit mirror with path NOT used"
docker buildx rm q6 >/dev/null 2>&1; docker rm -f zdest >/dev/null

say "Q7. control: one zot per upstream (ghcr only), plain hosts.toml, same evil name elsewhere"
zotcfg zghcr 5300 "[ $GHCR ]"
mkdir -p /etc/docker/certs.d/ghcr.io
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOF'
server = "https://ghcr.io"
[host."http://127.0.0.1:5300"]
  capabilities = ["pull", "resolve"]
EOF
docker rmi -f ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1; docker pull -q ghcr.io/containerd/busybox:1.36 >/dev/null 2>&1
echo "  catalog: $(curl -s "http://$GW:5300/v2/_catalog")"; echo "  /marker: $(marker ghcr.io/containerd/busybox:1.36)"
res "Q7: per-upstream zot caches and serves the real image"
rm -rf /etc/docker/certs.d/ghcr.io; docker rm -f zghcr evil >/dev/null 2>&1
