#!/bin/bash
# Install the runner DNS forwarder service (rfc GHA-018). Does NOT start it.
# Run from the unpacked release dir after deploy/install.sh:
#   sudo ./deploy/install-dns.sh [/etc/runbox/config.yaml]
#
# Creates the unprivileged runbox-dns user, installs the unit and a copy of the
# config readable by that user (the forwarder never reads the GitHub App
# key; the copy keeps the original config root-only). Re-run after config
# changes to dns.* (it copies the config again).
set -euo pipefail
cd "$(dirname "$0")/.."
[[ -e /etc/systemd/system/runbox.service ]] || { echo "run deploy/install.sh first (a 0.2x host: deploy/migrate-1.0.0.sh)"; exit 1; }
CFG=${1:-/etc/runbox/config.yaml}
[[ $EUID -eq 0 ]] || { echo "run as root"; exit 1; }
[[ -f "$CFG" ]] || { echo "config $CFG not found"; exit 1; }

id runbox-dns >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin runbox-dns
install -m 0644 deploy/runbox-dns.service /etc/systemd/system/runbox-dns.service
install -d -m 0711 /etc/runbox
install -m 0640 -o root -g runbox-dns "$CFG" /etc/runbox/dns.yaml
enabled=$(/usr/local/bin/runbox dns-config -config /etc/runbox/dns.yaml -key dns.enabled)
listen=$(/usr/local/bin/runbox dns-config -config /etc/runbox/dns.yaml -key dns.listen)
# the daemon registers runners over the control socket
id runbox >/dev/null 2>&1 && usermod -aG runbox-dns runbox
systemctl daemon-reload
echo
echo "Installed (dns.enabled + a runner config using it: $enabled; listen $listen)."
echo "Next:"
echo "  1. systemctl enable --now runbox-dns && journalctl -fu runbox-dns"
echo "  2. systemctl restart runbox   (opens $listen udp+tcp for runners; new runners use the forwarder)"
echo "  Rollback: runner.dns.use: host (or dns.enabled: false) in $CFG, restart runbox; systemctl disable --now runbox-dns"
