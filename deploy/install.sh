#!/bin/bash
# Install runbox (formerly gha-scaleset) on the host. Does NOT start it and does NOT restart docker.
# Run from the unpacked release dir:  sudo ./deploy/install.sh
# A host running gha-scaleset 0.2x: upgrade with deploy/migrate-1.0.0.sh instead.
set -euo pipefail
cd "$(dirname "$0")/.."

[[ $EUID -eq 0 ]] || { echo "run as root"; exit 1; }
if [[ -e /etc/systemd/system/gha-scaleset.service && ! -e /etc/systemd/system/runbox.service ]]; then
  echo "gha-scaleset 0.2x is installed here: run deploy/migrate-1.0.0.sh (it upgrades in place)"; exit 1
fi
docker info --format '{{json .Runtimes}}' | grep -q sysbox-runc || { echo "sysbox-runc not registered in docker"; exit 1; }
systemctl is-active --quiet sysbox || { echo "sysbox service not active"; exit 1; }

install -m 0755 bin/runbox /usr/local/bin/runbox
# The 0.2x name keeps working through 1.x (scripts that call it).
ln -sfn runbox /usr/local/bin/gha-scaleset
install -d -m 0755 /opt/runbox
install -m 0755 deploy/setup-network.sh /opt/runbox/setup-network.sh   # legacy fallback only
install -m 0644 README.md /opt/runbox/README.md
install -m 0644 deploy/runbox.service /etc/systemd/system/runbox.service
install -d -m 0700 /etc/runbox
[[ -f /etc/runbox/config.yaml ]] || install -m 0600 examples/01-minimal.yaml /etc/runbox/config.yaml
install -m 0644 config.schema.json /opt/runbox/config.schema.json

# Volume dirs (only used if configured): owned by the in-container runner uid
# 1001. Sysbox/idmapped mounts make host uid 1001 == container uid 1001.
install -d -m 0750 -o 1001 -g 1001 /srv/runbox/shared /srv/runbox/repos /srv/runbox/workflows

# Unprivileged daemon user (config `user: runbox`, rfc GHA-009):
# Docker access through the docker group, no login, no home.
id runbox >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin runbox
usermod -aG docker runbox
# registry cache / DNS forwarder control sockets (if used)
getent group runbox-registry-cache >/dev/null && usermod -aG runbox-registry-cache runbox
getent group runbox-dns >/dev/null && usermod -aG runbox-dns runbox

# Host runners with runner.sandbox.host.userns (rfc GHA-026 §5): reserve
# their uid/gid block (64 ranges of 65536 from 0x70000000) so useradd and
# other tools never hand it out. The daemon's preflight checks this exact
# line. No user is needed: the root helper writes the maps itself.
for f in /etc/subuid /etc/subgid; do
  touch "$f"
  # a host set up by 0.2x reserves it as gha-host-runners: the same block, kept
  grep -qxE '(runbox|gha)-host-runners:1879048192:4194304' "$f" || echo 'runbox-host-runners:1879048192:4194304' >>"$f"
done

# Runner image (builds locally; nothing is pushed anywhere).
RV=$(grep -oP '^ARG RUNNER_VERSION=\K.*' image/Dockerfile)
docker build -f image/Dockerfile -t "runbox-gha-runner:${RV}" .

systemctl daemon-reload
echo
echo "Installed. Next:"
echo "  1. put the GitHub App key in /etc/runbox/app.pem (0600) and edit /etc/runbox/config.yaml"
echo "  2. runbox -config /etc/runbox/config.yaml -check   (also checks network + firewall)"
echo "  3. sudo ./deploy/install-dns.sh /etc/runbox/config.yaml && systemctl enable --now runbox-dns   (runner DNS forwarder, on by default)"
echo "  4. systemctl enable --now runbox && journalctl -fu runbox"
