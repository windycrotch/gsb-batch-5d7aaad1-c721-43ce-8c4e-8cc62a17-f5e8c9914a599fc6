#!/bin/bash
# Idempotent host setup for gha-scaleset runners:
#   - docker bridge network "gha-ci" (own subnet, no inter-container traffic)
#   - firewall: runners reach the internet only; never the host, other docker
#     networks, Tailscale, or private/link-local ranges (except upstream DNS and
#     the optional registry mirror port on the registry cache).
# Safe to re-run.
#
# LEGACY (rfc GHA-009): since 0.5.0 the daemon does this itself at start when
# running as root (detected subnet/bridge/DNS, network.allow, same chains), so
# the unit no longer calls this script. Keep it only for daemons started
# without root.
set -euo pipefail

NET=${GHA_NET:-gha-ci}
SUBNET=${GHA_SUBNET:-10.213.0.0/24}
GW=${GHA_GW:-10.213.0.1}
BR=${GHA_BRIDGE:-br-gha-ci}
MIRROR_PORT=${GHA_MIRROR_PORT:-}        # e.g. 5000 if deploy/registry-mirror is used (legacy)
GATEWAY_PORT=${GHA_REGISTRY_CACHE_PORT:-}      # registry cache port on $GW (rfc GHA-006), e.g. 5500
CHAIN=GHA-CI
CHAIN_IN=GHA-CI-IN

log() { echo "[setup-network] $*"; }

# --- network -----------------------------------------------------------------
if ! docker network inspect "$NET" >/dev/null 2>&1; then
  # refuse to create an overlapping subnet
  mapfile -t nets < <(docker network ls -q)
  if docker network inspect "${nets[@]}" -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' 2>/dev/null \
       | tr ' ' '\n' | grep -qx "$SUBNET"; then
    log "subnet $SUBNET already used by another docker network; set GHA_SUBNET"; exit 1
  fi
  if ip -4 route show | awk '{print $1}' | grep -qx "$SUBNET"; then
    log "subnet $SUBNET already routed on host; set GHA_SUBNET"; exit 1
  fi
  docker network create --driver bridge \
    --subnet "$SUBNET" --gateway "$GW" \
    -o com.docker.network.bridge.name="$BR" \
    -o com.docker.network.bridge.enable_icc=false \
    -o com.docker.network.driver.mtu=1500 \
    --label io.bbb.gha-scaleset.managed=true \
    "$NET" >/dev/null
  log "created network $NET ($SUBNET on $BR)"
fi
BR_ACTUAL=$(docker network inspect "$NET" -f '{{index .Options "com.docker.network.bridge.name"}}')
[[ -n "$BR_ACTUAL" ]] && BR=$BR_ACTUAL

# Upstream DNS servers docker's embedded resolver forwards to (from systemd-resolved).
DNS=$(awk '/^nameserver/{print $2}' /run/systemd/resolve/resolv.conf 2>/dev/null | grep -E '^[0-9.]+$' || true)

# --- forward path (runner -> elsewhere): DOCKER-USER ----------------------------
iptables -N "$CHAIN" 2>/dev/null || iptables -F "$CHAIN"
iptables -A "$CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
for d in $DNS; do
  iptables -A "$CHAIN" -d "$d" -p udp --dport 53 -j RETURN
  iptables -A "$CHAIN" -d "$d" -p tcp --dport 53 -j RETURN
done
for cidr in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 169.254.0.0/16 127.0.0.0/8 224.0.0.0/4 0.0.0.0/8; do
  iptables -A "$CHAIN" -d "$cidr" -j DROP
done
iptables -A "$CHAIN" -j RETURN
iptables -C DOCKER-USER -i "$BR" -j "$CHAIN" 2>/dev/null || iptables -I DOCKER-USER 1 -i "$BR" -j "$CHAIN"

# --- host path (runner -> host itself, any host IP): INPUT ---------------------
iptables -N "$CHAIN_IN" 2>/dev/null || iptables -F "$CHAIN_IN"
iptables -A "$CHAIN_IN" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
for port in $MIRROR_PORT $GATEWAY_PORT; do
  [[ "$port" =~ ^[0-9]+$ ]] || { log "bad port '$port'"; exit 1; }
  iptables -A "$CHAIN_IN" -d "$GW" -p tcp --dport "$port" -j RETURN
done
iptables -A "$CHAIN_IN" -j DROP
iptables -C INPUT -i "$BR" -j "$CHAIN_IN" 2>/dev/null || iptables -I INPUT 1 -i "$BR" -j "$CHAIN_IN"

# Runners must not see IPv6 paths around these rules.
if docker network inspect "$NET" -f '{{.EnableIPv6}}' | grep -q true; then
  log "WARNING: $NET has IPv6 enabled; rules above are IPv4 only"; exit 1
fi

log "firewall ok: $BR -> internet only (dns: ${DNS:-none}, mirror port: ${MIRROR_PORT:-none}, registry cache port: ${GATEWAY_PORT:-none})"
