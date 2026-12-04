#!/bin/bash
# GHA-009 live check on bbb-invoices with a SCRATCH daemon (own scale set
# gha-e2e-009, network gha-e2e, chains GHAE2E/GHAE2E-IN, user gha-e2e, slices
# gha-runners*.slice, disk images under /var/lib/gha-scaleset/disks). Prod's
# network, chains and units are not touched. Runs as root on the host.
#
# Env: BIN (gha-scaleset under test), APPKEY (App key path), OUT (results dir).
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; OUT=${OUT:?}
W=/tmp/gha-e2e; NET=gha-e2e; U=gha-e2e; PFX=GHAE2E
exec >>"$OUT/e2e.out" 2>&1
res() { echo "RESULT $*"; }
step() { echo "--- $(date +%T) $*"; }
DPID=
cleanup() {
  step cleanup
  [ -n "$DPID" ] && kill "$DPID" 2>/dev/null && sleep 8
  for c in $(docker ps -aq --filter label=io.bbb.gha-scaleset.profile=default --filter name=gha-e2e-); do docker rm -f "$c" >/dev/null; done
  for m in $(findmnt -rn -o TARGET | grep -E '^/var/lib/gha-scaleset/disks/gha-e2e-' | sort -r); do umount -l "$m"; done
  rm -rf /var/lib/gha-scaleset/disks/gha-e2e-*
  for c in "$PFX" "$PFX-IN"; do
    while iptables -w -D DOCKER-USER -i br-gha-e2e -j "$c" 2>/dev/null; do :; done
    while iptables -w -D INPUT -i br-gha-e2e -j "$c" 2>/dev/null; do :; done
    iptables -w -F "$c" 2>/dev/null; iptables -w -X "$c" 2>/dev/null
  done
  docker network rm "$NET" >/dev/null 2>&1
  for s in gha-runners-default.slice gha-runners.slice; do systemctl stop "$s" 2>/dev/null; rm -f "/run/systemd/system/$s"; done
  systemctl daemon-reload
  docker rm -f gha-e2e-svc >/dev/null 2>&1
  userdel "$U" 2>/dev/null
  rm -rf "$W"
  echo "left: containers=$(docker ps -aq --filter name=gha-e2e- | wc -l) chains=$(iptables -w -S | grep -c "$PFX") net=$(docker network ls -q --filter name=^$NET\$ | wc -l) user=$(id $U >/dev/null 2>&1 && echo yes || echo no) slices=$(ls /run/systemd/system/gha-runners* 2>/dev/null | wc -l)"
}
trap cleanup EXIT
step setup
id "$U" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$U"
usermod -aG docker "$U"
mkdir -p "$W"; chmod 700 "$W"
cat >"$W/config.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-e2e-009
labels: [self-hosted, linux, x64, gha-e2e-009]
minRunners: 1
maxRunners: 1
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: bbb-gha-runner:0.3.0
  network: $NET
  cpus: 1
  memoryMB: 1024
  diskMB: 1024
  ioWriteMBps: 20
  namePrefix: gha-e2e-
  idleTimeout: 30m
limits: {cpus: 1.5, memoryMB: 1536}
user: $U
network:
  allow: [192.168.77.10:8080]
logLevel: debug
EOF
chmod 600 "$W/config.yaml"
step "check before setup (network missing -> expected failure)"
GHA_SCALESET_FW_CHAIN_PREFIX=$PFX timeout 60 "$BIN" -config "$W/config.yaml" -check 2>&1 | tail -2 | cut -c1-220
step "start scratch daemon"
GHA_SCALESET_FW_CHAIN_PREFIX=$PFX STATE_DIRECTORY=$W/state "$BIN" -config "$W/config.yaml" >"$W/daemon.log" 2>&1 &
DPID=$!
for _ in $(seq 60); do docker ps -q --filter name=gha-e2e- | grep -q . && break; sleep 2; done
sleep 8
grep -E 'firewall set up|runner slices|dropping privileges|running unprivileged|runner started|level=ERROR' "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-260
C=$(docker ps -q --filter name=gha-e2e- | head -1)
[ -n "$C" ] && res "1: runner started by the dropped daemon" || { res "1: NO RUNNER (FAIL)"; tail -20 "$W/daemon.log"; exit 1; }
CH=$(pgrep -f "^$BIN -config $W/config.yaml" | while read -r p; do [ "$(stat -c %U /proc/$p)" = "$U" ] && echo "$p"; done | head -1)
if [ -n "$CH" ]; then
  eff=$(grep CapEff /proc/$CH/status | awk '{print $2}'); bnd=$(grep CapBnd /proc/$CH/status | awk '{print $2}'); nnp=$(grep NoNewPrivs /proc/$CH/status | awk '{print $2}')
  res "2: daemon child runs as $(stat -c %U /proc/$CH), CapEff=$eff CapBnd=$bnd NoNewPrivs=$nnp"
  capsh --decode="$eff" | sed 's/^/    eff: /'
  [ "$eff" = "$bnd" ] && [ "$nnp" = 1 ] && res "2b: bounding set == kept caps, no_new_privs set" || res "2b: bounding/nnp NOT locked down (FAIL)"
else
  res "2: NO UNPRIVILEGED CHILD (FAIL)"
fi
pid=$(docker inspect -f '{{.State.Pid}}' "$C")
cg=$(cut -d: -f3 /proc/$pid/cgroup); echo "runner cgroup: $cg"
case "$cg" in *gha-runners-default.slice*) res "3: runner in profile slice";; *) res "3: runner NOT in slice (FAIL)";; esac
echo "slice cpu.max: $(cat /sys/fs/cgroup/gha.slice/gha-runners.slice/cpu.max 2>/dev/null || cat /sys/fs/cgroup/gha-runners.slice/cpu.max) memory.max: $(cat /sys/fs/cgroup/gha.slice/gha-runners.slice/memory.max 2>/dev/null || cat /sys/fs/cgroup/gha-runners.slice/memory.max)"
P=/sys/fs/cgroup${cg%/init.scope}; echo "runner io.max: $(cat "$P/io.max")"
grep -q 'wbps=20971520' "$P/io.max" && res "4: io write limit 20 MB/s set" || res "4: io limit missing (FAIL)"
echo "runner mounts:"; docker inspect -f '{{range .Mounts}}{{.Source}} -> {{.Destination}}{{"\n"}}{{end}}' "$C"
out=$(docker exec "$C" sh -c 'dd if=/dev/zero of=/home/runner/_work/big bs=1M count=1500 2>&1; df -m /home/runner/_work | tail -1')
echo "$out" | tail -3
wrote=$(echo "$out" | grep -oE '^[0-9]+ bytes' | head -1 | cut -d" " -f1)
[ -n "$wrote" ] && [ "$wrote" -lt $((1500 * 1048576)) ] && res "5: runner disk capped at diskMB ($wrote of $((1500 * 1048576)) bytes written)" || res "5: disk NOT capped (FAIL: $wrote)"
docker exec "$C" rm -f /home/runner/_work/big
docker run -d --name gha-e2e-svc --network bridge --entrypoint sh bbb-gha-runner:0.3.0 -c 'sleep 600' >/dev/null
SVC=$(docker inspect -f '{{.NetworkSettings.Networks.bridge.IPAddress}}' gha-e2e-svc)
r=$(docker exec "$C" sh -c "curl -s -m 4 -o /dev/null -w '%{http_code}' http://$SVC:80/ 2>&1 || echo blocked")
case "$r" in *000*|*blocked*) res "6: private address ($SVC) blocked from runner";; *) res "6: private address reachable (FAIL: $r)";; esac
r=$(docker exec "$C" sh -c "curl -s -m 8 -o /dev/null -w '%{http_code}' https://api.github.com/ 2>&1")
[ "$r" = 200 ] && res "7: internet + DNS reachable from runner" || res "7: internet FAILED ($r)"
iptables -w -S "$PFX" | grep -q "192.168.77.10/32 -p tcp -m tcp --dport 8080 -j RETURN" && res "8: network.allow entry installed before drops" || res "8: allow rule missing (FAIL)"
step "-check with daemon running (as root)"
GHA_SCALESET_FW_CHAIN_PREFIX=$PFX timeout 90 "$BIN" -config "$W/config.yaml" -check 2>&1 | grep -E "firewall ok|preflight ok|level=ERROR" | sed -E 's/^time=[^ ]+ //' | cut -c1-220
step "stop daemon: idle runner + its disk image removed"
kill "$DPID"; for _ in $(seq 30); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; DPID=
sleep 3
# the runner is < 2 min old and idle: kept across restart (0.4.2 rule); its disk stays with it
n=$(docker ps -q --filter name=gha-e2e- --filter label=io.bbb.gha-scaleset.managed=true | wc -l); imgs=$(find /var/lib/gha-scaleset/disks/ -maxdepth 1 -name "gha-e2e-*.img" 2>/dev/null | wc -l)
echo "after stop: runner containers=$n (young idle runner kept, expected 1) disk images=$imgs (expected 1)"
step "restart scratch daemon: adopts the runner, then remove it with -kill-busy-on-exit"
GHA_SCALESET_FW_CHAIN_PREFIX=$PFX STATE_DIRECTORY=$W/state "$BIN" -config "$W/config.yaml" -kill-busy-on-exit >"$W/daemon2.log" 2>&1 &
DPID=$!; sleep 15; kill "$DPID"; for _ in $(seq 40); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; DPID=
grep -E "adopting|runner removed|release runner disk" "$W/daemon2.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-160
n=$(docker ps -aq --filter name=gha-e2e- --filter label=io.bbb.gha-scaleset.managed=true | wc -l); imgs=$(find /var/lib/gha-scaleset/disks/ -maxdepth 1 -name "gha-e2e-*" 2>/dev/null | wc -l); mnts=$(findmnt -rn -o TARGET | grep -c "/var/lib/gha-scaleset/disks/gha-e2e-")
[ "$n" = 0 ] && [ "$imgs" = 0 ] && [ "$mnts" = 0 ] && res "9: runner removed with its disk image (no leftover files/mounts)" || res "9: leftovers (FAIL: containers=$n files=$imgs mounts=$mnts)"
echo "daemon log tail:"; tail -6 "$W/daemon.log" | sed -E 's/^time=[^ ]+ //' | cut -c1-200
echo DONE
