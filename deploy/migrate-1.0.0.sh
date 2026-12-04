#!/bin/bash
# Upgrade a gha-scaleset 0.2x host to runbox 1.0.0 in place (rfc RBX-001).
# Run as root from the unpacked 1.0.0 release dir. Does not restart Docker.
#
#   sudo ./deploy/migrate-1.0.0.sh            # dry run: prints every step, changes nothing
#   sudo ./deploy/migrate-1.0.0.sh --apply    # do it (writes an undo script first)
#
# What changes (each step skipped when already done; re-running is safe):
#   1. binary /usr/local/bin/runbox (gha-scaleset stays as a symlink to it)
#   2. /etc/gha-scaleset -> /etc/runbox (moved; /etc/gha-scaleset becomes a
#      symlink), "user: gha-scaleset" in the configs -> "user: runbox"
#   3. users/groups gha-scaleset, gha-dns, gha-registry-cache -> runbox,
#      runbox-dns, runbox-registry-cache (usermod -l / groupmod -n: same
#      uid/gid, so file ownership is unchanged)
#   4. units gha-scaleset, gha-dns, gha-registry-cache(-storage) -> runbox,
#      runbox-dns, runbox-registry-cache(-storage); drop-ins are carried over
#   5. start the new units in place of the old ones
#
# What stays (live state; the 1.x daemon finds it under the old names):
#   - the daemon's state dir /var/lib/gha-scaleset (runner disk images are
#     mounted there): the new unit gets a drop-in StateDirectory=gha-scaleset
#   - the Docker network gha-ci, /var/lib/gha-host-runners,
#     /srv/gha/registry-cache, the dns/cache control socket dirs
#     (RuntimeDirectory=gha-dns / gha-registry-cache drop-ins)
#   - running runners: adopted by the new daemon (labels, names: both read)
# The firewall chains GHA-CI/GHA-CI-IN are replaced by RUNBOX/RUNBOX-IN at
# the new daemon's first start.
#
# Busy runners: the daemon restarts like for any upgrade (busy runners are
# left running and adopted). --apply refuses while a job runs unless --force.
set -euo pipefail
cd "$(dirname "$0")/.."

APPLY=0 FORCE=0
for a in "$@"; do
  case $a in
    --apply) APPLY=1 ;;
    --force) FORCE=1 ;;
    -h|--help) sed -n '2,32p' "$0"; exit 0 ;;
    *) echo "unknown argument $a (see --help)"; exit 2 ;;
  esac
done
[[ $EUID -eq 0 ]] || { echo "run as root"; exit 1; }
[[ -x bin/runbox ]] || { echo "run from the unpacked 1.0.0 release dir (bin/runbox missing)"; exit 1; }
[[ -e /etc/systemd/system/gha-scaleset.service || -e /etc/systemd/system/runbox.service ]] ||
  { echo "no gha-scaleset install here: use deploy/install.sh"; exit 1; }
if [[ ! -e /etc/systemd/system/gha-scaleset.service && -e /etc/systemd/system/runbox.service ]]; then
  echo "already migrated (runbox.service, no gha-scaleset.service). The undo script of that run is"
  echo "in /var/backups/runbox/migrate-1.0.0-*/undo.sh. To update the binary: install -m 0755 bin/runbox /usr/local/bin/runbox"
  exit 0
fi

SD=/etc/systemd/system
STAMP=$(date +%Y%m%d-%H%M%S)
BACKUP=/var/backups/runbox/migrate-1.0.0-$STAMP
UNDO=$BACKUP/undo.sh
log() { echo "[migrate-1.0.0] $*"; }
# run: print the step; execute it only with --apply
run() {
  if [[ $APPLY == 1 ]]; then log "+ $*"; "$@"; else log "would: $*"; fi
}
undo() { [[ $APPLY == 1 ]] && printf '%s\n' "$*" >>"$UNDO"; return 0; }

# --- preflight ------------------------------------------------------------
busy=$(docker ps -q --filter label=io.bbb.gha-scaleset.managed=true --filter status=running 2>/dev/null | wc -l)
log "running runner containers: $busy (adopted by the new daemon; busy ones finish their job)"
if [[ $APPLY == 1 && $busy -gt 0 && $FORCE == 0 ]]; then
  log "jobs may be running: re-run with --force to restart the daemon anyway (busy runners are adopted), or drain first"
  exit 1
fi
if [[ $APPLY == 1 ]]; then
  install -d -m 0700 "$BACKUP"
  printf '#!/bin/bash\n# undo of migrate-1.0.0 at %s, run as root; steps in reverse order\nset -x\n' "$STAMP" >"$UNDO"
  chmod 0700 "$UNDO"
  cp -a "$SD"/gha-*.service "$SD"/gha-*.service.d "$BACKUP"/ 2>/dev/null || true
  [[ -L /etc/gha-scaleset ]] || cp -a /etc/gha-scaleset "$BACKUP/etc-gha-scaleset"
  cp -a /usr/local/bin/gha-scaleset "$BACKUP/gha-scaleset.bin" 2>/dev/null || true
  log "backup and undo script in $BACKUP (undo: $UNDO, then follow its last lines)"
fi

# --- 1. binary ------------------------------------------------------------
[[ -e /usr/local/bin/runbox ]] || undo "rm -f /usr/local/bin/runbox"
run install -m 0755 bin/runbox /usr/local/bin/runbox
if [[ ! -L /usr/local/bin/gha-scaleset ]]; then
  run ln -sfn runbox /usr/local/bin/gha-scaleset
  undo "rm -f /usr/local/bin/gha-scaleset; cp -a $BACKUP/gha-scaleset.bin /usr/local/bin/gha-scaleset"
fi

# --- 2. stop the old units (users can only be renamed when no process runs as them)
units=(gha-scaleset gha-dns gha-registry-cache gha-registry-cache-storage)
declare -A new=([gha-scaleset]=runbox [gha-dns]=runbox-dns [gha-registry-cache]=runbox-registry-cache
  [gha-registry-cache-storage]=runbox-registry-cache-storage)
declare -A was_enabled=() was_active=()
for u in "${units[@]}"; do
  [[ -e $SD/$u.service ]] || continue
  systemctl is-enabled --quiet "$u" 2>/dev/null && was_enabled[$u]=1
  systemctl is-active --quiet "$u" 2>/dev/null && was_active[$u]=1
done
log "old units enabled: ${!was_enabled[*]}; active: ${!was_active[*]}"
# The storage unit is not stopped: stopping it unmounts the cache image.
for u in gha-scaleset gha-registry-cache gha-dns; do
  [[ -n ${was_active[$u]:-} ]] && { run systemctl stop "$u"; undo "systemctl start $u"; }
done

# --- 3. /etc ----------------------------------------------------------------
if [[ -d /etc/gha-scaleset && ! -L /etc/gha-scaleset && ! -e /etc/runbox ]]; then
  run mv /etc/gha-scaleset /etc/runbox
  run ln -s runbox /etc/gha-scaleset
  undo "rm -f /etc/gha-scaleset; mv /etc/runbox /etc/gha-scaleset"
fi
# (/etc/gha-scaleset/ is /etc/runbox/ once moved: the symlink)
for f in /etc/gha-scaleset/*.yaml $(sed -nE 's#^ExecStart=.* -config ([^ ]+).*#\1#p' "$SD/gha-scaleset.service" 2>/dev/null); do
  [[ -f $f ]] && grep -qE '^user:[[:space:]]*gha-scaleset[[:space:]]*$' "$f" || continue
  run sed -i -E 's/^user:[[:space:]]*gha-scaleset[[:space:]]*$/user: runbox/' "$f"
  undo "sed -i -E 's/^user: runbox\$/user: gha-scaleset/' $f"
done

# --- 4. users (same uid/gid) -----------------------------------------------
for pair in gha-scaleset:runbox gha-dns:runbox-dns gha-registry-cache:runbox-registry-cache; do
  o=${pair%%:*} n=${pair##*:}
  if id "$o" >/dev/null 2>&1 && ! id "$n" >/dev/null 2>&1; then
    run usermod -l "$n" "$o"
    getent group "$o" >/dev/null && run groupmod -n "$n" "$o"
    undo "groupmod -n $o $n 2>/dev/null; usermod -l $o $n"
  fi
done

# --- 5. units ---------------------------------------------------------------
declare -A had=()
for u in "${units[@]}"; do
  [[ -e $SD/$u.service ]] || continue
  had[$u]=1
  n=${new[$u]}
  run install -m 0644 "deploy/$n.service" "$SD/$n.service"
  # the old unit's -config file (an install may keep it elsewhere than /etc)
  oldcfg=$(sed -nE 's#^ExecStart=.* -config ([^ ]+).*#\1#p' "$SD/$u.service" | tail -n1)
  oldcfg=${oldcfg/#\/etc\/gha-scaleset\//\/etc\/runbox\/}
  newcfg=$(sed -nE 's#^ExecStart=.* -config ([^ ]+).*#\1#p' "deploy/$n.service" | tail -n1)
  if [[ -n $oldcfg && -n $newcfg && $oldcfg != "$newcfg" ]]; then
    run sed -i "s# -config $newcfg# -config $oldcfg#" "$SD/$n.service"
  fi
  if [[ -d $SD/$u.service.d ]]; then
    run cp -a "$SD/$u.service.d" "$SD/$n.service.d"
    run sed -i 's#/etc/gha-scaleset/#/etc/runbox/#g' "$SD/$n.service.d/"*.conf
  fi
  # undo lines run in reverse: restore the old unit, then re-enable it
  [[ -n ${was_enabled[$u]:-} ]] && undo "systemctl daemon-reload; systemctl enable $u"
  undo "systemctl disable --now $n; rm -rf $SD/$n.service $SD/$n.service.d; cp -a $BACKUP/$u.service $SD/; [[ -d $BACKUP/$u.service.d ]] && cp -a $BACKUP/$u.service.d $SD/"
  [[ -n ${was_enabled[$u]:-} ]] && run systemctl disable "$u"
  run mv "$SD/$u.service" "$BACKUP/$u.service.removed"
  [[ -d $SD/$u.service.d ]] && run rm -rf "$SD/$u.service.d"
done
# keep the live state where it is (see the header)
keep() { # unit, dir name; then directives (StateDirectory, RuntimeDirectory)
  local u=$1 d=$2 f=$SD/$1.service.d/10-keep-0.2x-dirs.conf
  shift 2
  log "$([[ $APPLY == 1 ]] && echo + || echo would:) write $f: $* = $d"
  [[ $APPLY == 1 ]] || return 0
  install -d "$SD/$u.service.d"
  # each directive emptied first: they are lists, a plain line would add a second dir
  { echo "# migrate-1.0.0: keep the 0.2x state (rfc RBX-001)"; echo "[Service]"
    for k in "$@"; do echo "$k="; echo "$k=$d"; done; } >"$f"
}
# the daemon: state (runner disk images) and runtime (staging mounts of live runners)
[[ -n ${had[gha-scaleset]:-} ]] && keep runbox gha-scaleset StateDirectory RuntimeDirectory
[[ -n ${had[gha-dns]:-} ]] && keep runbox-dns gha-dns StateDirectory RuntimeDirectory
[[ -n ${had[gha-registry-cache]:-} ]] && keep runbox-registry-cache gha-registry-cache StateDirectory RuntimeDirectory
# the cache's data dir: the 0.2x path (the daemon's registryCache.dir
# default resolves to it as long as /srv/runbox/registry-cache doesn't exist)
if [[ -n ${had[gha-registry-cache]:-} && -d /srv/gha/registry-cache && ! -d /srv/runbox/registry-cache ]]; then
  run sed -i 's#/srv/runbox/registry-cache#/srv/gha/registry-cache#' "$SD/runbox-registry-cache.service" "$SD/runbox-registry-cache-storage.service"
fi
run systemctl daemon-reload
undo "systemctl daemon-reload"

# --- 6. start ---------------------------------------------------------------
for u in gha-registry-cache-storage gha-dns gha-registry-cache gha-scaleset; do
  n=${new[$u]}
  [[ -n ${was_enabled[$u]:-} ]] && run systemctl enable "$n"
  [[ -n ${was_active[$u]:-} ]] && run systemctl start "$n"
done
if [[ $APPLY == 1 && -n ${was_active[gha-scaleset]:-} ]]; then
  sleep 5
  systemctl is-active --quiet runbox || { journalctl -u runbox -n 40 --no-pager; log "runbox did not start: undo with $UNDO"; exit 1; }
  cfg=$(sed -nE 's#^ExecStart=.* -config ([^ ]+).*#\1#p' "$SD/runbox.service" | tail -n1)
  /usr/local/bin/runbox -config "$cfg" -check || log "WARNING: -check failed (see above)"
fi
if [[ $APPLY == 1 ]]; then
  # undo runs its lines in reverse
  tac "$UNDO" | grep -v '^#\|^set -x' >"$UNDO.rev"
  { printf '#!/bin/bash\n# undo of migrate-1.0.0 at %s (reverse order); then reinstall the 0.2x binary\nset -x\n' "$STAMP"; cat "$UNDO.rev"
    echo "systemctl start gha-registry-cache-storage gha-dns gha-registry-cache gha-scaleset 2>/dev/null"; } >"$UNDO"
  rm -f "$UNDO.rev"
  log "done. Undo: $UNDO (the 0.2x binary is in $BACKUP/gha-scaleset.bin)"
else
  log "dry run: nothing changed. Re-run with --apply."
fi
