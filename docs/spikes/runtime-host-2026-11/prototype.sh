#!/bin/bash
# Prototype: host runner primitives (run as root on bbb-invoices). Cleans up.
set -u
IMG=bbb-gha-runner:g17; R=/var/lib/gha-hostproto; N=hp$$
cleanup() {
  [ -n "${PID:-}" ] && kill -9 "$PID" 2>/dev/null
  sleep 1
  umount -R "$R/run/merged" 2>/dev/null; umount -l "$R/run/merged" 2>/dev/null
  ip link del "v$N" 2>/dev/null; ip netns del "$N" 2>/dev/null
  systemctl stop "gha-hostproto-$N.scope" gha-hostproto.slice 2>/dev/null
  rm -rf "$R"
  echo "cleanup done: $(ls / | wc -l) host / entries"
}
trap cleanup EXIT
echo "host / entries before: $(ls / | wc -l)"
mkdir -p "$R/lower" "$R/run/upper" "$R/run/work" "$R/run/merged" "$R/run/docker"
t0=$(date +%s); cid=$(docker create "$IMG"); docker export "$cid" | tar -x -C "$R/lower"; docker rm "$cid" >/dev/null
echo "rootfs unpacked in $(( $(date +%s) - t0 ))s, $(du -sh "$R/lower" | cut -f1)"
mount -t overlay overlay -o "lowerdir=$R/lower,upperdir=$R/run/upper,workdir=$R/run/work" "$R/run/merged" && echo overlay-ok
# net: netns + veth into the gha-ci bridge, IP from the bridge subnet's top
BR=$(docker network inspect gha-ci -f '{{index .Options "com.docker.network.bridge.name"}}'); GW=$(docker network inspect gha-ci -f '{{(index .IPAM.Config 0).Gateway}}')
IP=${GW%.*}.250
ip netns add "$N"; ip link add "v$N" type veth peer name eth0 netns "$N"; ip link set "v$N" master "$BR" up
ip -n "$N" addr add "$IP/24" dev eth0; ip -n "$N" link set eth0 up; ip -n "$N" link set lo up; ip -n "$N" route add default via "$GW"
echo "net: $IP via $GW on $BR"
# cgroup: own slice-like dir, delegated

cat > "$R/run/merged/sb.sh" <<'EOF'
#!/bin/bash
# inside: new mount/pid/uts/ipc ns, in the runner netns + cgroup
set -e
M="$1"   # the overlay itself: never create anything on the host's /
mount --make-rprivate /
mount --bind "$M" "$M"
mount --bind "$2" $M/var/lib/docker   # nested docker data: not on the overlay
mount -t proc -o nosuid,nodev,noexec proc $M/proc
mount -t sysfs -o ro,nosuid,nodev,noexec sysfs $M/sys
mount -t cgroup2 -o nosuid,nodev,noexec cgroup2 $M/sys/fs/cgroup   # cgroup ns: the scope is its root
mount -t tmpfs -o mode=1777,nosuid,nodev tmpfs $M/tmp
mount -t tmpfs -o mode=755,nosuid,dev tmpfs $M/dev
for d in null zero full random urandom tty; do touch $M/dev/$d; mount --bind /dev/$d $M/dev/$d; done
mkdir -p $M/dev/pts $M/dev/shm $M/dev/net; mount -t devpts -o newinstance,ptmxmode=0666 devpts $M/dev/pts; ln -s pts/ptmx $M/dev/ptmx
touch $M/dev/net/tun; mount --bind /dev/net/tun $M/dev/net/tun
mount -t tmpfs tmpfs $M/dev/shm; mount -t tmpfs tmpfs $M/run
mkdir -p $M/.old; cd $M; pivot_root . .old; umount -l /.old; rmdir /.old
hostname runner-proto
exec setpriv --bounding-set -sys_module,-sys_rawio,-sys_boot -- /bin/bash /probe.sh
EOF
cat > "$R/run/merged/probe.sh" <<'EOF'
update-alternatives --set iptables /usr/sbin/iptables-nft >/dev/null 2>&1
echo "inside: $(hostname) pid1=$(cat /proc/1/comm) blockdev=$(ls /dev | grep -cE '^(sd|nvme|vd|loop)' || true) cg=$(cat /proc/self/cgroup)"
head -c 1 /dev/sda-x 2>/dev/null; mknod /dev/sda-early b 8 0 && (head -c 1 /dev/sda-early >/dev/null 2>&1 && echo "EARLY-READABLE before dockerd" || echo early-denied); rm -f /dev/sda-early
mkdir -p /sys/fs/cgroup/init 2>/dev/null; echo $$ > /sys/fs/cgroup/init/cgroup.procs 2>&1 | head -1
dockerd >/tmp/d.log 2>&1 & for i in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
docker info --format 'dockerd {{.Driver}}' 2>&1 | tail -1
docker run --rm alpine:3.20 sh -c 'wget -qO- -T5 http://example.com >/dev/null && echo nested-net-ok' 2>&1 | tail -3; grep -E "level=(error|warn)" /tmp/d.log | tail -3 | cut -c1-260
docker run --rm --cap-add SYS_ADMIN --security-opt seccomp=unconfined --security-opt apparmor=unconfined debian:bookworm-slim sh -c 'apt-get -qq update >/dev/null && apt-get -qq install -y bubblewrap >/dev/null && bwrap --die-with-parent --unshare-pid --ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true && echo bwrap-nested-ok' 2>&1 | tail -1
echo "probe cgroup: $(cat /proc/self/cgroup)"; for d in /sys/fs/cgroup /sys/fs/cgroup/init; do echo "$d progs: $(bpftool cgroup show $d 2>/dev/null | tail -n +2 | tr -s ' ' | tr '\n' ';')"; done
mknod /dev/sda-probe b 8 0 2>/dev/null && echo mknod-created-on-dev; head -c 512 /dev/sda-probe >/dev/null 2>&1 && echo "MKNOD-READ-SDA (needs device cgroup)" || echo mknod-read-denied
apt-get remove -y -qq perl-base >/dev/null 2>&1; rm -rf --no-preserve-root / 2>/dev/null; echo rmrf-done
EOF
chmod +x "$R/run/merged/sb.sh"
echo "nameserver $GW" > "$R/run/merged/etc/resolv.conf"; echo "runner-proto" > "$R/run/merged/etc/hostname"
# start: join cgroup + netns, then new mount/pid/uts/ipc ns
systemd-run --quiet --scope --unit "gha-hostproto-$N" --slice gha-hostproto.slice -p DevicePolicy=closed -p DeviceAllow="/dev/null rw" -p DeviceAllow="/dev/zero rw" -p DeviceAllow="/dev/full rw" -p DeviceAllow="/dev/random rw" -p DeviceAllow="/dev/urandom rw" -p DeviceAllow="/dev/tty rw" -p DeviceAllow="/dev/net/tun rw" -p DeviceAllow="char-pts rw" -p DeviceAllow="char-/dev/console rw" -p MemoryMax=2G -p Delegate=yes -- bash -c "exec ip netns exec $N unshare --mount --pid --fork --uts --ipc --cgroup --propagation private $R/run/merged/sb.sh $R/run/merged $R/run/docker" 2>&1 | tail -12 &
PID=$!
wait $PID 2>/dev/null
echo "upper whiteouts: $(find "$R/run/upper" -type c 2>/dev/null | wc -l); lower intact: $(test -x "$R/lower/usr/bin/perl" && echo yes || echo no)"
