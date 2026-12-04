#!/bin/bash
# Starts a private dockerd, then runs exactly one job with the JIT config.
set -euo pipefail

log() { echo "[runbox-entrypoint] $*" >&2; }
log "gha-runner ${RUNBOX_RUNNER_VERSION:-dev} ($(sed -n 's/^revision=//p' /etc/gha-runner-version 2>/dev/null || echo unknown))"
# The daemon sends each setting as RUNBOX_<X>; a daemon up to 0.23.0 sends the
# old names only (rfc RBX-001). Use the new name, else the old one.
compat() { local n=$1 o=$2; [[ -n "${!n:-}" || -z "${!o:-}" ]] || export "$n=${!o}"; }
compat RUNBOX_CONFINED GHA_RUNNER_CONFINED
compat RUNBOX_DNS GHA_RUNNER_DNS
compat RUNBOX_REGISTRY_CACHE_URL GHA_REGISTRY_CACHE_URL
compat RUNBOX_REGISTRY_CACHE_TOKEN GHA_REGISTRY_CACHE_TOKEN
compat RUNBOX_REGISTRY_CACHE_REGISTRIES GHA_REGISTRY_CACHE_REGISTRIES
compat RUNBOX_JOB_MOUNTS GHA_SCALESET_JOB_MOUNTS
# Startup phases for the daemon's prep metrics (read from the host via
# /proc/<pid>/root): "<phase> <unix seconds with ns>". World-readable, no secrets.
# /run/gha-phases: the same file for a daemon up to 0.23.0.
PHASES=/run/runbox-phases
mark() { printf '%s %s\n' "$1" "$(date +%s.%N)" >>"$PHASES"; }
: >"$PHASES"; chown root:runner "$PHASES"; chmod 0664 "$PHASES"   # the job hook (uid runner) appends (truncated: a kept root has the last run's)
ln -sfn "$PHASES" /run/gha-phases
mark entrypoint
# Drop to the runner user (uid 1001, groups runner/docker/sudo) keeping the environment.
as_runner() { setpriv --reuid=runner --regid=runner --init-groups -- env HOME=/home/runner USER=runner LOGNAME=runner "$@"; }

if [[ -z "${ACTIONS_RUNNER_INPUT_JITCONFIG:-}" ]]; then
  log "ACTIONS_RUNNER_INPUT_JITCONFIG is not set"; exit 64
fi

# --- confined runc runner (rfc GHA-017) ---------------------------------------
# runbox starts runc runners (and host runners, whose sandbox gives
# them their own cgroup namespace and a fresh /proc) with every capability but SYS_MODULE,
# SYS_RAWIO and SYS_BOOT, seccomp/AppArmor/the /proc+/sys masks lifted and the
# default device cgroup (no host block devices). Before dockerd: delegate the
# cgroup v2 controllers to it, and re-protect /proc (Docker's masks were lifted
# only so dockerd can write this network namespace's /proc/sys/net).
confine() {
  mount -o remount,rw /sys/fs/cgroup 2>/dev/null || true   # host runners: already rw
  mkdir -p /sys/fs/cgroup/init
  # cgroup v2: a cgroup with processes can't delegate controllers. Move
  # everything (this shell first) to a leaf; repeat, since the command
  # substitution's own process is still in the root while it runs.
  echo $$ >/sys/fs/cgroup/init/cgroup.procs
  local p ctl
  for _ in 1 2 3 4 5; do
    for p in $(cat /sys/fs/cgroup/cgroup.procs); do echo "$p" >/sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true; done
    [[ -s /sys/fs/cgroup/cgroup.procs ]] || break
  done
  ctl=$(sed -e 's/ / +/g' -e 's/^/+/' /sys/fs/cgroup/cgroup.controllers)
  echo "$ctl" >/sys/fs/cgroup/cgroup.subtree_control
  mount --bind /proc/sys /proc/sys
  mount --bind /proc/sys/net /proc/sys/net
  mount -o remount,bind,ro /proc/sys
  local f
  for f in /proc/sysrq-trigger /proc/kcore /proc/keys /proc/timer_list /proc/latency_stats /proc/sched_debug; do
    [[ -e "$f" ]] && mount --bind /dev/null "$f"
  done
  for f in /proc/bus /proc/fs /proc/irq /proc/acpi /proc/scsi; do
    [[ -d "$f" ]] && mount --bind "$f" "$f" && mount -o remount,bind,ro "$f"
  done
  return 0
}
if [[ "${RUNBOX_CONFINED:-}" == 1 ]]; then
  confine || { log "confined runner setup failed"; exit 70; }
fi
unset RUNBOX_CONFINED GHA_RUNNER_CONFINED

# --- private Docker daemon ---------------------------------------------------
# Pick the iptables backend that works on this kernel (nft first, legacy fallback).
if iptables-nft -t nat -L -n >/dev/null 2>&1; then
  update-alternatives --set iptables /usr/sbin/iptables-nft >/dev/null
  update-alternatives --set ip6tables /usr/sbin/ip6tables-nft >/dev/null
elif iptables-legacy -t nat -L -n >/dev/null 2>&1; then
  update-alternatives --set iptables /usr/sbin/iptables-legacy >/dev/null
  update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy >/dev/null
else
  log "no usable iptables backend (nat table unavailable)"; exit 70
fi

daemon_json='{"log-driver":"json-file","log-opts":{"max-size":"20m","max-file":"2"},"features":{"buildkit":true}}'
if [[ -n "${DOCKERD_REGISTRY_MIRROR:-}" ]]; then
  daemon_json=$(jq -c --arg m "$DOCKERD_REGISTRY_MIRROR" '. + {"registry-mirrors":[$m]}' <<<"$daemon_json")
  # plain-http mirror on the CI network
  if [[ "$DOCKERD_REGISTRY_MIRROR" == http://* ]]; then
    host=${DOCKERD_REGISTRY_MIRROR#http://}; host=${host%%/*}
    daemon_json=$(jq -c --arg h "$host" '. + {"insecure-registries":[$h]}' <<<"$daemon_json")
  fi
fi
# DNS forwarder (rfc GHA-018): containers the job starts (container:, services:,
# docker run, builds, compose) resolve through the same servers as the runner.
# Docker's embedded DNS in user networks forwards to these; the default bridge
# writes them into the container's resolv.conf. A job can still override them.
if [[ -n "${RUNBOX_DNS:-}" ]]; then
  daemon_json=$(jq -c --arg d "$RUNBOX_DNS" '. + {"dns": ($d | split(","))}' <<<"$daemon_json")
fi
echo "$daemon_json" > /etc/docker/daemon.json

# Registry cache (rfc GHA-006): per-registry mirrors through the registry cache with
# this runner's token, credential helper config. No-op without RUNBOX_REGISTRY_CACHE_*.
mark config
/usr/local/bin/runbox-registries render
# The token is only for the login relay (via its 0600 file); don't leak it
# into the job environment.
unset RUNBOX_REGISTRY_CACHE_TOKEN GHA_REGISTRY_CACHE_TOKEN GHA_GATEWAY_TOKEN
# Relay the job's `docker login`s to the registry cache (rfc GHA-021): watches
# the runner's and the container job's plain Docker configs; ends with the
# container.
if [[ -s /home/runner/.config/gha/registry-cache.env ]]; then
  # The watcher runs as root with the runner's HOME: job containers write
  # their docker configs as root (0600), which the runner user cannot read
  # (rfc GHA-030). It only reads configs and relays them to the cache.
  HOME=/home/runner /usr/local/bin/docker-credential-runbox watch </dev/null >/dev/null 2>&1 &
fi

mark dockerd_start
# A kept root (runner.sticky, rfc GHA-026) carries the previous runner's pid
# files and sockets; their pids may belong to another process here.
rm -f /var/run/docker.pid /var/run/docker.sock /run/docker/containerd/containerd.pid \
  /var/run/docker/containerd/containerd.pid /run/containerd/containerd.pid
dockerd --group docker >/var/log/dockerd.log 2>&1 &
dockerd_pid=$!
# 0.2 s polls: the readiness wait is part of every job's startup.
for _ in $(seq 1 300); do
  if docker info >/dev/null 2>&1; then break; fi
  if ! kill -0 "$dockerd_pid" 2>/dev/null; then
    log "dockerd exited:"; tail -50 /var/log/dockerd.log >&2; exit 70
  fi
  sleep 0.2
done
docker info >/dev/null 2>&1 || { log "dockerd not ready after 60s"; tail -50 /var/log/dockerd.log >&2; exit 70; }
mark dockerd_ready
log "dockerd ready ($(docker info --format '{{.ServerVersion}} {{.Driver}}'))"

# --- persistent volumes (optional) ---------------------------------------------
for d in "${RUNNER_SHARED_DIR:-}" "${RUNNER_REPO_DIR:-}"; do
  [[ -n "$d" && -d "$d" ]] || continue
  if ! as_runner test -w "$d"; then
    log "warning: $d is not writable by runner (uid 1001); fix ownership on the host"
  fi
done

# --- one job ------------------------------------------------------------------
cleanup() {
  kill -TERM "$dockerd_pid" 2>/dev/null || true
  wait "$dockerd_pid" 2>/dev/null || true
}
trap cleanup EXIT

cd /home/runner
mark runner_start
as_runner /home/runner/run.sh &
runner_pid=$!
trap 'kill -TERM "$runner_pid" 2>/dev/null' TERM INT
rc=0
wait "$runner_pid" || rc=$?
log "runner exited rc=$rc"
exit "$rc"
