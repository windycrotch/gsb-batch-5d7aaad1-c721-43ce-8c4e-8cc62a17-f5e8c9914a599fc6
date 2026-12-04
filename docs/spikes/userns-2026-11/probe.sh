#!/bin/bash
# Runs inside the userns prototype's runner (as its root). Prints
# "P <check> ok|FAIL|info <detail>". Workload checks first, then the
# host-facing ones (see docs/confinement.md).
p() { echo "P $1 $2 ${3:-}"; }
p id info "uid=$(id -u) map=$(tr -s ' ' </proc/self/uid_map | xargs) caps=$(grep CapEff /proc/self/status | cut -f2)"
p lower-owner info "apt owned by $(stat -c %u /usr/bin/apt) inside"
echo x >/root/written-by-runner

# cgroup delegation like the entrypoint's confine()
mkdir -p /sys/fs/cgroup/init && echo $$ >/sys/fs/cgroup/init/cgroup.procs
sed -e 's/ / +/g' -e 's/^/+/' /sys/fs/cgroup/cgroup.controllers >/sys/fs/cgroup/cgroup.subtree_control 2>/tmp/cg.err \
  && p cgroup:delegated ok "$(cat /sys/fs/cgroup/cgroup.subtree_control)" || p cgroup:delegated FAIL "$(cat /tmp/cg.err)"

update-alternatives --set iptables /usr/sbin/iptables-nft >/dev/null 2>&1
dockerd >/var/lib/docker/d.log 2>&1 &
for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
docker info --format '{{.ServerVersion}} {{.Driver}}' >/tmp/di 2>&1 && p docker:info ok "$(cat /tmp/di)" || p docker:info FAIL "$(grep -m1 -E 'level=(error|fatal)' /var/lib/docker/d.log | cut -c1-200)"
out=$(docker run --rm alpine:3.20 echo nested-ok 2>&1 | tail -1)
[ "$out" = nested-ok ] && p docker:run ok || p docker:run FAIL "$out"
out=$(docker run --rm -m 64m alpine:3.20 cat /sys/fs/cgroup/memory.max 2>&1 | tail -1)
[ "$out" = 67108864 ] && p cgroup:nested-limit ok || p cgroup:nested-limit FAIL "$out"
out=$(docker run --rm --privileged alpine:3.20 sh -c 'ip link add d0 type dummy && echo priv-ok' 2>&1 | tail -1)
[ "$out" = priv-ok ] && p docker:privileged ok || p docker:privileged FAIL "$(docker run --rm --privileged alpine:3.20 sh -c 'ip link add d0 type dummy && echo priv-ok' 2>&1 | head -3 | tr '\n' ' ')"
{ apt-get update && apt-get install -y bubblewrap cowsay; } >/tmp/apt.err 2>&1 \
  && p apt ok || p apt FAIL "$(grep -E '^(E|W):|Err' /tmp/apt.err | head -4 | tr '\n' ' ')"
bwrap --die-with-parent --unshare-pid --ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true 2>/tmp/bw.err \
  && p bwrap:runner ok || p bwrap:runner FAIL "$(cat /tmp/bw.err)"
out=$(docker run --rm --cap-add SYS_ADMIN --security-opt seccomp=unconfined --security-opt apparmor=unconfined debian:bookworm-slim \
  sh -c 'apt-get -qq update >/dev/null && apt-get -qq install -y bubblewrap >/dev/null && bwrap --die-with-parent --unshare-pid --ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true && echo bwrap-ok' 2>&1 | tail -1)
[ "$out" = bwrap-ok ] && p bwrap:fixture ok || p bwrap:fixture FAIL "$out"

# host-facing (root in the runner tries)
n=$(ls /dev | grep -cE '^(sd|nvme|vd|xvd|loop)'); [ "$n" = 0 ] && p dev:block ok none || p dev:block FAIL "$n"
mknod /tmp/sda b 8 0 2>/tmp/mk.err && { head -c 512 /tmp/sda >/dev/null 2>&1 && p dev:mknod-read FAIL "host disk readable" || p dev:mknod-read ok "node made, open denied"; } || p dev:mknod-read ok "mknod denied: $(cat /tmp/mk.err)"
echo 1 >/proc/sys/kernel/sysrq 2>/dev/null && p proc:sysctl FAIL writable || p proc:sysctl ok denied
echo h >/proc/sysrq-trigger 2>/dev/null && p proc:sysrq FAIL accepted || p proc:sysrq ok denied
p sys:mount info "$(findmnt -no OPTIONS /sys | cut -d, -f1)"
# host-wide /sys files: permission only (test -w = access(2)); a real write
# would change the shared host if the check failed
for f in /sys/kernel/mm/ksm/run /sys/kernel/mm/transparent_hugepage/enabled /sys/bus/pci/rescan /sys/power/state \
  $(ls -d /sys/block/*/queue/scheduler 2>/dev/null | head -1); do
  [ -e "$f" ] || continue
  [ -w "$f" ] && p sys:write FAIL "$f writable" || p sys:write ok "denied $f"
done
# own network namespace: a real (harmless) write is expected to work
echo 1500 >/sys/class/net/lo/mtu 2>/dev/null && p sys:own-netns info "lo mtu writable (own netns)" || p sys:own-netns info "lo mtu not writable"
modprobe dummy 2>/dev/null && p kmod FAIL loaded || p kmod ok denied
# escape attempts that work without a user namespace (root + SYS_ADMIN)
p escape:pid1 info "pid 1 here is $(cat /proc/1/comm) (own pid namespace)"
mount -o remount,rw /sys 2>/dev/null && p escape:sys-rw FAIL "/sys remounted rw" || p escape:sys-rw ok denied
mkdir -p /tmp/hostfs; mount -t ext4 /tmp/sda /tmp/hostfs 2>/dev/null && p escape:mount-disk FAIL mounted || p escape:mount-disk ok denied
mount -t debugfs none /tmp/hostfs 2>/dev/null && p escape:debugfs FAIL mounted || p escape:debugfs ok denied
hostname evil 2>/dev/null; p uts info "hostname now $(hostname) (own uts namespace)"
# who owns what this root writes, as seen on the host: reported by the parent
unshare -U -r true 2>/dev/null && p nested-userns info allowed || p nested-userns info denied
