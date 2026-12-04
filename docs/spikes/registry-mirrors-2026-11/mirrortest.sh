#!/bin/bash
# Spike for rfc GHA-006: which pull paths honour which mirror config.
# Run as root inside a throwaway runner, e.g.:
#   docker run -d --runtime sysbox-runc --network gha-ci -v $PWD/mirrortest.sh:/mt.sh:ro --entrypoint sleep bbb-gha-runner:0.2.0 1500
#   docker exec <id> bash /mt.sh
# Results (2026-11-05): rfc/archive/GHA-006-registry-caches.md
# Runs as root inside a throwaway Sysbox runner. Which pull paths honour which
# mirror configuration on Docker 29 (containerd image store)?
set -u
H=busybox:1.36                         # docker.io
G=ghcr.io/containerd/busybox:1.36      # ghcr.io
say() { echo; echo "== $*"; }
up() {
  dockerd >/tmp/dd.log 2>&1 &
  for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
  for p in 5000 5001; do
    for _ in $(seq 40); do curl -fs "http://127.0.0.1:$p/v2/" >/dev/null 2>&1 && break; sleep 0.5; done
  done
}
down() { kill "$(pidof dockerd)" 2>/dev/null; while pidof dockerd >/dev/null; do sleep 0.3; done; }
restart() { down; up; }
hits() { docker logs "$1" 2>&1 | grep -cE "\"(GET|HEAD) /v2/$2/manifests"; }
clean() { docker rmi -f "$H" "$G" >/dev/null 2>&1; docker builder prune -af >/dev/null 2>&1; docker buildx prune -af >/dev/null 2>&1; true; }
check() { # <label> <proxy> <repo> <before>
  local now; now=$(hits "$2" "$3")
  if [ "$now" -gt "$4" ]; then echo "RESULT $1: VIA MIRROR ($2 +$((now - $4)))"; else echo "RESULT $1: direct (mirror not used)"; fi
}

echo '{}' >/etc/docker/daemon.json
up
docker info -f 'docker {{.ServerVersion}}, storage {{.Driver}} {{.DriverStatus}}'
docker run -d --name hub  --restart always -p 5001:5000 -e REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io registry:2 >/dev/null 2>&1
docker run -d --name ghcr --restart always -p 5000:5000 -e REGISTRY_PROXY_REMOTEURL=https://ghcr.io registry:2 >/dev/null 2>&1
for p in 5000 5001; do for _ in $(seq 40); do curl -fs "http://127.0.0.1:$p/v2/" >/dev/null && break; sleep 0.5; done; done

say "A. docker.io via daemon.json registry-mirrors, docker pull"
echo '{"registry-mirrors":["http://127.0.0.1:5001"]}' >/etc/docker/daemon.json; restart; clean
b=$(hits hub library/busybox); docker pull -q "$H" >/dev/null; check A hub library/busybox "$b"

say "B. ghcr.io: registry-mirrors only applies to docker.io? docker pull $G"
clean; b=$(hits ghcr containerd/busybox); docker pull -q "$G" >/dev/null; check B ghcr containerd/busybox "$b"

say "C. ghcr.io via /etc/docker/certs.d/ghcr.io/hosts.toml (no restart)"
mkdir -p /etc/docker/certs.d/ghcr.io
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOT'
server = "https://ghcr.io"
[host."http://127.0.0.1:5000"]
  capabilities = ["pull", "resolve"]
EOT
clean; b=$(hits ghcr containerd/busybox); docker pull -q "$G" >/dev/null; check C ghcr containerd/busybox "$b"
say "C2. same, after dockerd restart"
restart; clean; b=$(hits ghcr containerd/busybox); docker pull -q "$G" >/dev/null; check C2 ghcr containerd/busybox "$b"
rm -rf /etc/docker/certs.d/ghcr.io

say "D. ghcr.io via /etc/containerd/certs.d/ghcr.io/hosts.toml (after restart)"
mkdir -p /etc/containerd/certs.d/ghcr.io
cat >/etc/containerd/certs.d/ghcr.io/hosts.toml <<'EOT'
server = "https://ghcr.io"
[host."http://127.0.0.1:5000"]
  capabilities = ["pull", "resolve"]
EOT
restart; clean; b=$(hits ghcr containerd/busybox); docker pull -q "$G" >/dev/null; check D ghcr containerd/busybox "$b"
rm -rf /etc/containerd/certs.d/ghcr.io

say "E. explicit mirror address in the image name (works for any registry)"
clean; b=$(hits ghcr containerd/busybox); docker pull -q 127.0.0.1:5000/containerd/busybox:1.36 >/dev/null; check E ghcr containerd/busybox "$b"
docker rmi -f 127.0.0.1:5000/containerd/busybox:1.36 >/dev/null 2>&1

echo '{"registry-mirrors":["http://127.0.0.1:5001"]}' >/etc/docker/daemon.json; restart

say "F. docker build, default builder, FROM docker.io (registry-mirrors set)"
mkdir -p /tmp/ctx && printf 'FROM %s\nRUN true\n' "$H" >/tmp/ctx/Dockerfile
clean; b=$(hits hub library/busybox); timeout 180 docker build -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check F hub library/busybox "$b"

say "G. docker build, default builder, FROM ghcr.io, without hosts.toml"
printf 'FROM %s\nRUN true\n' "$G" >/tmp/ctx/Dockerfile
clean; b=$(hits ghcr containerd/busybox); timeout 180 docker build -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check G ghcr containerd/busybox "$b"

say "G2. docker build, default builder, FROM ghcr.io, WITH /etc/docker/certs.d/ghcr.io/hosts.toml"
mkdir -p /etc/docker/certs.d/ghcr.io
cat >/etc/docker/certs.d/ghcr.io/hosts.toml <<'EOT'
server = "https://ghcr.io"
[host."http://127.0.0.1:5000"]
  capabilities = ["pull", "resolve"]
EOT
clean; b=$(hits ghcr containerd/busybox); timeout 180 docker build -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check G2 ghcr containerd/busybox "$b"
say "G3. services/container: style pull (docker create) of ghcr image WITH hosts.toml"
clean; b=$(hits ghcr containerd/busybox); docker create "$G" true >/dev/null 2>&1; check G3 ghcr containerd/busybox "$b"
rm -rf /etc/docker/certs.d/ghcr.io

say "H. buildx docker-container driver WITHOUT buildkitd config, FROM docker.io"
docker buildx create --name plain --driver docker-container --driver-opt network=host >/dev/null
printf 'FROM %s\nRUN true\n' "$H" >/tmp/ctx/Dockerfile
b=$(hits hub library/busybox); timeout 240 docker buildx build --builder plain -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check H hub library/busybox "$b"

say "I. buildx docker-container driver WITH buildkitd.toml mirrors (docker.io + ghcr.io)"
cat >/tmp/bk.toml <<'EOF'
[registry."docker.io"]
  mirrors = ["127.0.0.1:5001"]
[registry."ghcr.io"]
  mirrors = ["127.0.0.1:5000"]
[registry."127.0.0.1:5001"]
  http = true
[registry."127.0.0.1:5000"]
  http = true
EOF
docker buildx create --name mirrored --driver docker-container --driver-opt network=host --buildkitd-config /tmp/bk.toml >/dev/null
b=$(hits hub library/busybox); timeout 240 docker buildx build --builder mirrored -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check I-hub hub library/busybox "$b"
printf 'FROM %s\nRUN true\n' "$G" >/tmp/ctx/Dockerfile
b=$(hits ghcr containerd/busybox); timeout 240 docker buildx build --builder mirrored -q /tmp/ctx >/dev/null 2>&1 || echo "  (build rc=$?)"; check I-ghcr ghcr containerd/busybox "$b"

say "J. job bypass: job removes registry-mirrors and reloads dockerd (SIGHUP, as root/sudo)"
echo '{}' >/etc/docker/daemon.json; kill -HUP "$(pidof dockerd)"; sleep 1
clean; b=$(hits hub library/busybox); docker pull -q "$H" >/dev/null; check J hub library/busybox "$b"

say "K. job-defined mirror: job points registry-mirrors at its own URL and reloads"
echo '{"registry-mirrors":["http://127.0.0.1:5001"]}' >/etc/docker/daemon.json; kill -HUP "$(pidof dockerd)"; sleep 1
clean; b=$(hits hub library/busybox); docker pull -q "$H" >/dev/null; check K hub library/busybox "$b"

say "L. second pull of the same image: cache hit (upstream not contacted for blobs)"
docker logs hub 2>&1 | grep -E "GET /v2/library/busybox/(manifests|blobs)" | tail -3 | cut -c1-160
