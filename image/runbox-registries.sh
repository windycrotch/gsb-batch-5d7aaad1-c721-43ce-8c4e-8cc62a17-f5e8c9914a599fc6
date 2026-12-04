#!/bin/bash
# runbox-registries: registry cache client config for this runner (rfc GHA-006).
#
#   runbox-registries render     (entrypoint, as root) write config from env:
#        RUNBOX_REGISTRY_CACHE_URL      e.g. http://10.213.0.1:5500
#        RUNBOX_REGISTRY_CACHE_TOKEN    this runner's token
#        RUNBOX_REGISTRY_CACHE_REGISTRIES  comma-separated, e.g. docker.io,ghcr.io
#   runbox-registries off|on     (jobs: sudo runbox-registries off) bypass the registry cache
#                             for the rest of the job / restore it
#   runbox-registries show       print the active routing
#
# Writes, per registry R:
#   /etc/docker/certs.d/R/hosts.toml   mirror with path /v2/r/<token>/R and
#                                      override_path (docker pull/run/build,
#                                      services:, container:). Read per pull:
#                                      off/on take effect without a restart.
#   /etc/runbox/buildkitd.toml   same for buildx docker-container builders
#                                (also /etc/gha-scaleset/buildkitd.toml, the 0.2x path)
#                                      (setup-buildx-action: buildkitd-config:)
#   ~runner/.config/gha/registry-cache.env    URL + token for docker-credential-runbox
#                                      (the entrypoint runs `docker-credential-runbox watch`:
#                                      relays the job's docker logins to the cache)
# ~runner/.docker/config.json gets NO credential helper (rfc GHA-021): logins stay
# in Docker's default plain form, usable by any tool or container that mounts it.
set -euo pipefail
CERTS=${GHA_CERTS_DIR:-/etc/docker/certs.d}
STATE=${GHA_STATE_DIR:-/etc/runbox}
RHOME=${GHA_RUNNER_HOME:-/home/runner}
RUSER=${GHA_RUNNER_USER:-runner}
OFF="$STATE/registries.off"

upstream() { # registry -> upstream server URL (the fallback when the registry cache is down)
  case "$1" in
    docker.io) echo "https://registry-1.docker.io" ;;
    # Plain http only for private/loopback addresses, like the registry cache itself
    # (go-containerregistry): self-hosted registries on the LAN. Public
    # registries are always https.
    localhost|localhost:*|127.*|10.*|192.168.*|172.1[6-9].*|172.2[0-9].*|172.3[01].*) echo "http://$1" ;;
    *) echo "https://$1" ;;
  esac
}

# owned_by_runner: chown to the runner user (skipped by the tests, which
# don't run as root).
owned_by_runner() { [[ -n "${GHA_REGISTRIES_TEST:-}" ]] || chown "$RUSER:$RUSER" "$@"; }

valid_registry() { [[ "$1" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]{1,5})?$ ]]; }

render() {
  local url=${RUNBOX_REGISTRY_CACHE_URL:-${GHA_REGISTRY_CACHE_URL:-}} tok=${RUNBOX_REGISTRY_CACHE_TOKEN:-${GHA_REGISTRY_CACHE_TOKEN:-}}
  local regs=${RUNBOX_REGISTRY_CACHE_REGISTRIES:-${GHA_REGISTRY_CACHE_REGISTRIES:-}}
  [[ -n "$url" && -n "$tok" && -n "$regs" ]] || return 0
  [[ "$url" =~ ^http://[0-9.]+:[0-9]+$ ]] || { echo "runbox-registries: bad RUNBOX_REGISTRY_CACHE_URL" >&2; return 1; }
  [[ "$tok" =~ ^[A-Za-z0-9_-]{16,128}$ ]] || { echo "runbox-registries: bad RUNBOX_REGISTRY_CACHE_TOKEN" >&2; return 1; }
  install -d -m 0755 "$STATE"
  local hostport=${url#http://} bk="$STATE/buildkitd.toml" list=()
  IFS=, read -r -a list <<<"$regs"
  : >"$bk.tmp"
  printf '[registry."%s"]\n  http = true\n' "$hostport" >>"$bk.tmp"
  for r in "${list[@]}"; do
    r=${r// /}
    [[ -n "$r" ]] || continue
    valid_registry "$r" || { echo "runbox-registries: skipping invalid registry '$r'" >&2; continue; }
    install -d -m 0755 "$CERTS/$r"
    cat >"$CERTS/$r/hosts.toml.gha" <<EOF
# rendered by runbox-registries for the runbox registry cache
server = "$(upstream "$r")"
[host."$url/v2/r/$tok/$r"]
  capabilities = ["pull", "resolve"]
  override_path = true
EOF
    chmod 0644 "$CERTS/$r/hosts.toml.gha"
    # BuildKit prepends /v2 to a mirror's path itself (containerd hosts.toml
    # with override_path does not): "<gw>/r/<tok>/<R>" -> /v2/r/<tok>/<R>/...
    printf '[registry."%s"]\n  mirrors = ["%s/r/%s/%s"]\n' "$r" "$hostport" "$tok" "$r" >>"$bk.tmp"
  done
  mv "$bk.tmp" "$bk"
  chmod 0644 "$bk"
  # credential helper config (runner only: the token is this runner's secret)
  install -d -m 0700 "$RHOME/.config" "$RHOME/.config/gha"
  printf 'RUNBOX_REGISTRY_CACHE_URL=%s\nRUNBOX_REGISTRY_CACHE_TOKEN=%s\n' "$url" "$tok" >"$RHOME/.config/gha/registry-cache.env"
  chmod 0600 "$RHOME/.config/gha/registry-cache.env"
  owned_by_runner "$RHOME/.config" "$RHOME/.config/gha" "$RHOME/.config/gha/registry-cache.env"
  # Drop a credsStore "gha" an older image (< rfc GHA-021) put into the
  # runner's Docker config: containers mounting it would need the helper.
  local cfg="$RHOME/.docker/config.json"
  if [[ -s "$cfg" ]] && jq -e '.credsStore == "gha"' "$cfg" >/dev/null 2>&1; then
    jq 'del(.credsStore)' "$cfg" >"$cfg.tmp" && mv "$cfg.tmp" "$cfg"
    chmod 0600 "$cfg"
    owned_by_runner "$cfg"
  fi
  rm -f "$OFF"
  enable
}

enable() {
  for f in "$CERTS"/*/hosts.toml.gha; do
    [[ -e "$f" ]] || continue
    cp "$f" "${f%.gha}"
  done
}

disable() {
  for f in "$CERTS"/*/hosts.toml.gha; do
    [[ -e "$f" ]] || continue
    rm -f "${f%.gha}"
  done
}

need_root() { [[ $EUID -eq 0 || -n "${GHA_REGISTRIES_TEST:-}" ]] || { echo "runbox-registries $1: run with sudo" >&2; exit 1; }; }

case "${1:-show}" in
  render) need_root render; render ;;
  off)
    need_root off; disable; : >"$OFF"
    echo "registry cache bypassed: pulls go straight to the registries (buildx builders created after this too;"
    echo "pass a buildkitd config without mirrors, or none, to setup-buildx-action)"
    ;;
  on) need_root on; rm -f "$OFF"; enable; echo "registry cache enabled" ;;
  show)
    if [[ -e "$OFF" ]]; then echo "registry cache: OFF (bypassed)"; fi
    found=0
    for f in "$CERTS"/*/hosts.toml.gha; do
      [[ -e "$f" ]] || continue
      found=1
      r=$(basename "$(dirname "$f")")
      if [[ -e "${f%.gha}" ]]; then echo "$r -> registry cache"; else echo "$r -> direct"; fi
    done
    [[ $found == 1 ]] || echo "no registries routed through the registry cache"
    ;;
  *) echo "usage: runbox-registries render|off|on|show" >&2; exit 2 ;;
esac
