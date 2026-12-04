#!/bin/bash
# Install the registry cache service (rfc GHA-006). Does NOT start it, does
# NOT restart docker. Run from the unpacked release dir after deploy/install.sh:
#   sudo ./deploy/install-registry-cache.sh [/etc/runbox/config.yaml]
#
# Creates the unprivileged runbox-registry-cache user, installs the unit and a
# copy of the config readable by that user (the cache never reads the GitHub
# App key, but the copy keeps the original config root-only).
set -euo pipefail
cd "$(dirname "$0")/.."
[[ -e /etc/systemd/system/runbox.service ]] || { echo "run deploy/install.sh first (a 0.2x host: deploy/migrate-1.0.0.sh)"; exit 1; }
CFG=${1:-/etc/runbox/config.yaml}
[[ $EUID -eq 0 ]] || { echo "run as root"; exit 1; }
[[ -f "$CFG" ]] || { echo "config $CFG not found"; exit 1; }

id runbox-registry-cache >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin runbox-registry-cache
install -d -m 0755 /opt/runbox
install -m 0644 deploy/runbox-registry-cache.service /etc/systemd/system/runbox-registry-cache.service
install -m 0644 deploy/runbox-registry-cache-storage.service /etc/systemd/system/runbox-registry-cache-storage.service
install -m 0640 -o root -g runbox-registry-cache "$CFG" /etc/runbox/registry-cache.yaml
# /etc/runbox is 0700 for the App key; let runbox-registry-cache traverse to its file only
chmod 0711 /etc/runbox
dir=$(/usr/local/bin/runbox registry-cache-config -config /etc/runbox/registry-cache.yaml -key registryCache.dir)
port=$(/usr/local/bin/runbox registry-cache-config -config /etc/runbox/registry-cache.yaml -key registryCache.port)
if [[ "$dir" != /srv/runbox/registry-cache ]]; then
  sed -i "s#^ReadWritePaths=.*#ReadWritePaths=-$dir#" /etc/systemd/system/runbox-registry-cache.service
  sed -i "s#^ExecStop=-/bin/umount .*#ExecStop=-/bin/umount $dir#" /etc/systemd/system/runbox-registry-cache-storage.service
fi
# must exist before the unit starts (systemd builds the sandbox first)
install -d -m 0750 -o runbox-registry-cache -g runbox-registry-cache "$dir"
# the daemon opens $port for runners itself (from registryCache.listen)
getent group runbox-registry-cache >/dev/null && id runbox >/dev/null 2>&1 && usermod -aG runbox-registry-cache runbox
systemctl daemon-reload
echo
echo "Installed. Next:"
echo "  1. set registryCache.enabled: true and runner.registries in $CFG, then re-run this script (copies it)"
echo "  2. systemctl enable --now runbox-registry-cache-storage runbox-registry-cache && journalctl -fu runbox-registry-cache"
echo "  3. systemctl restart runbox   (opens port $port for runners; -check probes the registry cache)"
