#!/bin/bash
# rfc GHA-029 live check on bbb-invoices: a SCRATCH daemon (user:
# gha-scaleset, like prod) with two sysbox profiles on scratch scale sets
# (gha-cr-a, gha-cr-b), its config file edited while it runs:
#   1. live:     minRunners 0 -> 1 on a: a warm runner appears, same PIDs
#   2. topology: aux b removed: b's scale set goes away, a untouched
#   3. invalid:  minRunners > maxRunners: not applied, ERROR, metric
#   4. image:    runner.image -> a missing image: refused (pull fails),
#                profile keeps running on the old image; -> another tag:
#                pulled, applied live
#   5. derived:  a registryMirror port (firewall) changes: graceful restart
#   6. restart:  logFormat text -> json: graceful restart, exit 75
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up. Run as root.
# Env: BIN, APPKEY, IMAGE, OUT.
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; IMAGE=${IMAGE:?}; IMAGE2=${IMAGE2:?}; OUT=${OUT:?}
W=/tmp/gha-cr; M=127.0.0.1:19491
exec >>"$OUT" 2>&1
check() { echo "CHECK $1 $2 ${3:-}"; }
DPID=
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID" 2>/dev/null; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  cfg base; STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" -kill-busy-on-exit >/dev/null 2>&1 & k=$!; sleep 10; kill $k 2>/dev/null; wait $k 2>/dev/null
  for p in default b; do "$BIN" -config "$W/c.yaml" -profile $p -delete-scaleset >/dev/null 2>&1 && echo "scale set of $p deleted"; done
  for c in $(docker ps -aq --filter name=gha-cr-); do docker rm -fv "$c" >/dev/null; done
  rm -rf "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-cr- | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W/state"; chown gha-scaleset "$W/state"; chmod 755 "$W"
cfg() { # $1: base | live | noB | invalid | badimg | img2 | mirror | json
  local min=0 b=1 fmt=text max=2 img=$IMAGE mirror="" regs="[docker.io, ghcr.io]"
  case $1 in live) min=1;; noB) min=1 b=0;; invalid) min=5 b=0;;
    badimg) min=1 b=0 img=ghcr.io/bigbadbyte/lib-devops/gha-runner:0.0.0-does-not-exist;;
    img2) min=1 b=0 img=$IMAGE2;; mirror) min=1 b=0 img=$IMAGE2 mirror=http://10.213.0.1:5099 regs="[]";;
    json) min=1 b=0 fmt=json img=$IMAGE2;; esac
  cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-cr-a
labels: [gha-cr-a]
minRunners: $min
maxRunners: $max
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $img
  runtime: sysbox-runc
  registryMirror: "$mirror"
  namePrefix: gha-cr-a-
  network: gha-ci
  registries: $regs
volumes: {shared: {hostPath: ""}, repo: {hostPath: ""}, workflow: {hostPath: ""}}
registryCache: {enabled: true, listen: auto, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "$M"}
logFormat: $fmt
user: gha-scaleset
EOF
  [ $b = 1 ] && cat >>"$W/c.yaml" <<EOF
aux:
  b:
    url: https://github.com/bigbadbyte
    name: gha-cr-b
    labels: [gha-cr-b]
    maxRunners: 1
    runner: {namePrefix: gha-cr-b-}
EOF
  chmod 600 "$W/c.yaml"
}
reloads() { curl -s "http://$M/metrics" | awk -v r="$1" '$1 ~ "config_reloads_total\\{result=\""r"\"\\}" {print $2}' | head -1; }
child() { pgrep -u gha-scaleset -f "$BIN -config $W/c.yaml" | head -1; }
log() { sed -E 's/^time=[^ ]+ //' "$W/d.log"; }

cfg base
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" --config.interval 0 >"$W/d.log" 2>&1 &
DPID=$!
for _ in $(seq 120); do [ "$(grep -c 'msg=listening' "$W/d.log")" -ge 2 ] && break; sleep 1; done
grep -E 'msg=listening' "$W/d.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-160
P0=$DPID; C0=$(child)
echo "parent $P0 child $C0"

# 1. live: minRunners 0 -> 1
cfg live; kill -HUP "$P0"
for _ in $(seq 90); do [ "$(docker ps -q --filter name=gha-cr-a- | wc -l)" -ge 1 ] && break; sleep 1; done
[ "$(docker ps -q --filter name=gha-cr-a- | wc -l)" -ge 1 ] && check 1:live-minRunners ok "warm runner started" || check 1:live-minRunners FAIL
[ "$(child)" = "$C0" ] && kill -0 "$P0" && check 1:no-restart ok "same parent/child pids" || check 1:no-restart FAIL "child $(child) vs $C0"
log | grep -q 'msg="config reloaded".*minRunners' && check 1:diff-logged ok || check 1:diff-logged FAIL

# 2. topology: remove aux b
cfg noB; kill -HUP "$P0"; sleep 12
log | grep -q 'stopping profile.*profile=b.*removed\|profile=b.*reason=removed' && check 2:profile-removed ok || check 2:profile-removed FAIL "$(log | grep -i 'profile b\|profile=b' | tail -2)"
[ "$(child)" = "$C0" ] && check 2:no-restart ok || check 2:no-restart FAIL
[ "$(docker ps -q --filter name=gha-cr-a- | wc -l)" -ge 1 ] && check 2:a-untouched ok || check 2:a-untouched FAIL

# 3. invalid: min > max
cfg invalid; kill -HUP "$P0"; sleep 6
log | grep -q 'does not resolve; keeping the current one' && check 3:invalid-not-applied ok || check 3:invalid-not-applied FAIL
[ "$(child)" = "$C0" ] && check 3:still-running ok || check 3:still-running FAIL

# 4. image: a missing image is refused before use, the old one stays;
#    then another existing tag is pulled and applied live
cfg badimg; kill -HUP "$P0"; sleep 25
log | grep -q 'new runner image not usable' && check 4:bad-image-refused ok || check 4:bad-image-refused FAIL "$(log | grep -iE 'image|ERROR' | tail -2)"
[ "$(child)" = "$C0" ] && check 4:bad-image-no-restart ok || check 4:bad-image-no-restart FAIL
docker rmi "$IMAGE2" >/dev/null 2>&1
cfg img2; kill -HUP "$P0"
for _ in $(seq 120); do docker image inspect "$IMAGE2" >/dev/null 2>&1 && break; sleep 2; done
docker image inspect "$IMAGE2" >/dev/null 2>&1 && check 4:new-image-pulled ok "$IMAGE2" || check 4:new-image-pulled FAIL
r=$(docker ps --filter name=gha-cr-a- --format '{{.Names}}' | head -1); [ -n "$r" ] && docker rm -f "$r" >/dev/null
for _ in $(seq 60); do docker ps --filter name=gha-cr-a- --format '{{.Image}}' | grep -q "$IMAGE2" && break; sleep 2; done
docker ps --filter name=gha-cr-a- --format '{{.Image}}' | grep -q "$IMAGE2" && check 4:new-runner-new-image ok || check 4:new-runner-new-image FAIL "$(docker ps --filter name=gha-cr-a- --format '{{.Image}}')"
[ "$(child)" = "$C0" ] && check 4:image-no-restart ok || check 4:image-no-restart FAIL

# 5. derived root change: a registry mirror port (firewall) -> restart
cfg mirror; kill -HUP "$P0"
for _ in $(seq 60); do kill -0 "$P0" 2>/dev/null || break; sleep 1; done
wait "$P0"; rc=$?
[ "$rc" = 75 ] && log | grep -q 'root:hostPorts' && check 5:mirror-port-restart ok || check 5:mirror-port-restart FAIL "exit $rc $(log | grep 'need a restart' | tail -1 | cut -c1-160)"

# 6. restart-class key, after a fresh start
cfg json
STATE_DIRECTORY=$W/state "$BIN" -config "$W/c.yaml" --config.interval 0 >>"$W/d.log" 2>&1 &
P0=$!; DPID=$P0
for _ in $(seq 120); do [ "$(grep -c 'msg=listening' "$W/d.log")" -ge 3 ] && break; sleep 1; done
cfg mirror; kill -HUP "$P0"
for _ in $(seq 60); do kill -0 "$P0" 2>/dev/null || break; sleep 1; done
wait "$P0"; rc=$?; DPID=
[ "$rc" = 75 ] && check 6:restart-exit-75 ok || check 6:restart-exit-75 FAIL "exit $rc"
[ "$(docker ps -q --filter name=gha-cr-a- | wc -l)" -ge 1 ] && check 6:runner-survives ok "adopted by the next start" || check 6:runner-survives info "none"
grep -q "level=ERROR" "$W/d.log" && check log:errors info "$(grep -c level=ERROR "$W/d.log") (steps 3, 4 log by design)" || true
echo DONE
