#!/bin/bash
# One-time migration of an existing install to 0.6.0 (registry gateway ->
# registry cache, disk image for cap: hard). Idempotent; run as root from the
# unpacked 0.6.0 release dir. Does not restart Docker.
#
#   sudo ./deploy/migrate-0.6.0.sh <daemon config.yaml> [<old cache dir>]
#
# Steps:
#   1. config: gateway: -> registryCache:, dir -> /srv/gha/registry-cache
#      (backup <config>.bak-pre-0.6.0); explicit storage.limit required.
#   2. user gha-gateway -> gha-registry-cache (same uid/gid, renamed), daemon
#      user added to its group.
#   3. old unit gha-gateway stopped + disabled + removed (backup kept),
#      new unit gha-registry-cache installed.
#   4. old cache dir moved to the new path; the new unit's ExecStartPre
#      moves it into the disk image on first start.
#   5. start gha-registry-cache, restart gha-scaleset (runners re-registered).
# Rollback: see the printed commands at the end.
set -euo pipefail
cd "$(dirname "$0")/.."
CFG=${1:?daemon config}
OLDDIR=${2:-/srv/gha/cache}
NEWDIR=/srv/gha/registry-cache
BIN=/usr/local/bin/gha-scaleset
[[ $EUID -eq 0 ]] || { echo "run as root"; exit 1; }
[[ -x bin/gha-scaleset ]] || { echo "run from the unpacked release dir"; exit 1; }
log() { echo "[migrate-0.6.0] $*"; }

# 1. config
if grep -q '^gateway:' "$CFG"; then
  cp -p "$CFG" "$CFG.bak-pre-0.6.0"
  sed -i 's/^gateway:/registryCache:/' "$CFG"
  log "config: gateway: -> registryCache: (backup $CFG.bak-pre-0.6.0)"
fi
if grep -qE "^\s+dir: $OLDDIR\s*$" "$CFG"; then
  sed -i -E "s#^(\s+dir: )$OLDDIR\s*\$#\1$NEWDIR#" "$CFG"
  log "config: registryCache.dir $OLDDIR -> $NEWDIR"
fi
install -m 0755 bin/gha-scaleset "$BIN"
dir=$("$BIN" registry-cache-config -config "$CFG" -key registryCache.dir)
img=$("$BIN" registry-cache-config -config "$CFG" -key registryCache.storage.imagePath)
lim=$("$BIN" registry-cache-config -config "$CFG" -key registryCache.storage.limitBytes)
if [[ -n "$img" && "$lim" == 0 ]]; then
  echo "registryCache.storage.limit must be set explicitly for the disk image (cap: hard)"; exit 1
fi

# 2. user (the old service must be stopped first: usermod refuses a user in use)
if [[ -f /etc/systemd/system/gha-gateway.service ]]; then
  systemctl stop gha-gateway || true
fi
if id gha-gateway >/dev/null 2>&1 && ! id gha-registry-cache >/dev/null 2>&1; then
  usermod -l gha-registry-cache gha-gateway
  groupmod -n gha-registry-cache gha-gateway
  log "user gha-gateway renamed to gha-registry-cache (uid/gid kept)"
fi
id gha-registry-cache >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin gha-registry-cache
id gha-scaleset >/dev/null 2>&1 && usermod -aG gha-registry-cache gha-scaleset

# 3. units
if [[ -f /etc/systemd/system/gha-gateway.service ]]; then
  systemctl stop gha-gateway || true
  systemctl disable gha-gateway 2>/dev/null || true
  mkdir -p /var/backups/gha-scaleset
  mv /etc/systemd/system/gha-gateway.service /var/backups/gha-scaleset/gha-gateway.service.bak-pre-0.6.0
  [[ -d /etc/systemd/system/gha-gateway.service.d ]] && mv /etc/systemd/system/gha-gateway.service.d /var/backups/gha-scaleset/gha-gateway.service.d.bak-pre-0.6.0
  log "old unit gha-gateway stopped and removed (backup in /var/backups/gha-scaleset)"
fi
rm -f /etc/systemd/system/gha-scaleset.service.d/gateway.conf
rmdir /etc/systemd/system/gha-scaleset.service.d 2>/dev/null || true
install -m 0644 deploy/gha-registry-cache.service /etc/systemd/system/gha-registry-cache.service
install -m 0644 deploy/gha-registry-cache-storage.service /etc/systemd/system/gha-registry-cache-storage.service
if [[ "$dir" != "$NEWDIR" ]]; then
  sed -i "s#^ReadWritePaths=.*#ReadWritePaths=-$dir#" /etc/systemd/system/gha-registry-cache.service
  sed -i "s#^ExecStop=-/bin/umount .*#ExecStop=-/bin/umount $dir#" /etc/systemd/system/gha-registry-cache-storage.service
fi
install -m 0640 -o root -g gha-registry-cache "$CFG" /etc/gha-scaleset/registry-cache.yaml
rm -f /etc/gha-scaleset/gateway.yaml
# old copies of helpers
rm -f /usr/local/bin/gha-scaleset-gateway /opt/gha-scaleset/gateway-storage.sh

# 4. cache dir (the unit's ExecStartPre moves it into the image)
if [[ -d "$OLDDIR" && ! -e "$dir" ]]; then
  mv "$OLDDIR" "$dir"
  log "cache dir $OLDDIR -> $dir"
fi
install -d -m 0750 -o gha-registry-cache -g gha-registry-cache "$dir"

# 5. start
systemctl daemon-reload
systemctl enable gha-registry-cache-storage gha-registry-cache
systemctl start gha-registry-cache   # pulls in the storage unit first
sleep 3
systemctl is-active --quiet gha-registry-cache || { journalctl -u gha-registry-cache -n 30 --no-pager; exit 1; }
if [[ -n "$img" ]]; then
  findmnt -n -o SOURCE,FSTYPE,SIZE "$dir" || { log "ERROR: $img is not mounted at $dir on the host"; exit 1; }
else
  log "cache dir is a plain directory (storage.image: none or cap: soft)"
fi
systemctl restart gha-scaleset
log "done. Rollback (if needed):"
echo "  systemctl disable --now gha-registry-cache; umount $dir"
echo "  mv /var/backups/gha-scaleset/gha-gateway.service.bak-pre-0.6.0 /etc/systemd/system/gha-gateway.service"
echo "  usermod -l gha-gateway gha-registry-cache; groupmod -n gha-gateway gha-registry-cache"
echo "  cp -p $CFG.bak-pre-0.6.0 $CFG; reinstall the 0.5.1 binary; systemctl daemon-reload; systemctl start gha-gateway; systemctl restart gha-scaleset"
echo "  (the cache content is inside ${img:-$dir}; mount it at the old dir, or let it refill)"
