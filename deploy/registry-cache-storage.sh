#!/bin/bash
# LEGACY (0.6.0): the unit now runs `gha-scaleset registry-cache-storage`,
# which also makes the disk image the default for cap: hard. Kept for units
# installed before 0.6.0.
# Root helper for gha-registry-cache.service (ExecStartPre=+): prepares the cache
# directory and, when registryCache.storage.image is set, a hard-capped ext4 image of
# exactly the configured limit, loop-mounted at registryCache.dir. Idempotent.
#
#   registry-cache-storage.sh <config.yaml>
#
# The limit must be set explicitly for the image (the default min(...) rule
# depends on free space and would change on every start; see rfc GHA-006 §5).
# Growing an existing image (larger limit) is done online with resize2fs;
# shrinking is refused (stop the registry cache, move or delete the image).
set -euo pipefail
CFG=${1:?config}
BIN=${GHA_SCALESET_BIN:-/usr/local/bin/runbox}
USER_=${GHA_REGISTRY_CACHE_USER:-gha-registry-cache}

val() { "$BIN" registry-cache-config -config "$CFG" -key "$1"; }
DIR=$(val registryCache.dir)
IMG=$(val registryCache.storage.image)
LIMIT=$(val registryCache.storage.limitBytes)
PREALLOC=$(val registryCache.storage.preallocate)

install -d -m 0750 -o "$USER_" -g "$USER_" "$DIR"
[[ -n "$IMG" ]] || exit 0

[[ "$LIMIT" -gt 0 ]] || { echo "registryCache.storage.image needs an explicit registryCache.storage.limit" >&2; exit 1; }
if [[ ! -e "$IMG" ]]; then
  install -d -m 0750 "$(dirname "$IMG")"
  if [[ "$PREALLOC" == true ]]; then
    fallocate -l "$LIMIT" "$IMG"
  else
    truncate -s "$LIMIT" "$IMG"
  fi
  chmod 0600 "$IMG"
  mkfs.ext4 -q -F -L gha-cache -m 0 "$IMG"
  echo "created $IMG ($LIMIT bytes, preallocate=$PREALLOC)"
fi
size=$(stat -c %s "$IMG")
if [[ "$LIMIT" -gt "$size" ]]; then
  if [[ "$PREALLOC" == true ]]; then fallocate -l "$LIMIT" "$IMG"; else truncate -s "$LIMIT" "$IMG"; fi
  grew=1
elif [[ "$LIMIT" -lt "$size" ]]; then
  echo "refusing to shrink $IMG ($size -> $LIMIT bytes); stop the registry cache and recreate it" >&2
  exit 1
fi
if ! mountpoint -q "$DIR"; then
  mount -o loop,nodev,nosuid,noexec "$IMG" "$DIR"
fi
# direct I/O on the loop device (QUESTIONS Q9: writes are otherwise cached
# twice); online, harmless when the kernel refuses it (stays buffered)
losetup --direct-io=on "$(findmnt -n -o SOURCE --target "$DIR")" 2>/dev/null || true
if [[ "${grew:-0}" == 1 ]]; then
  loop=$(findmnt -n -o SOURCE --target "$DIR")
  losetup -c "$loop" && resize2fs "$loop" >/dev/null && echo "grew $IMG to $LIMIT bytes"
fi
chown "$USER_:$USER_" "$DIR"
chmod 0750 "$DIR"
