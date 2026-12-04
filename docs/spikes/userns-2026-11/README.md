# Host runner in a user namespace (rfc GHA-026 phase 5), 2026-11

Question: can a `host` runner run as root inside its own user namespace,
mapped to an unprivileged host uid range, and still do everything a job
needs (Docker, nested and privileged containers, apt, bwrap) - without
chown-ing the image and without subuid/`newuidmap`?

Answer: **yes** (`results-bbb-invoices-2026-11-13.txt`).

## How (`proto/main.go`)

- The child is cloned with `CLONE_NEWUSER` plus mount, pid, uts, ipc, net,
  cgroup namespaces. The parent (host root) has the kernel write the maps
  (`SysProcAttr.Uid/GidMappings`, 0 -> 300000, 65536 ids): no subuid entry,
  no setuid `newuidmap`.
- **`Credential{Uid: 0, Gid: 0}` is required.** Without it the child keeps
  host uid 0, which is outside the map: it runs as the overflow uid 65534
  with no capabilities and every mount fails `EPERM`. This was the first
  prototype's failure, not the kernel or AppArmor
  (`apparmor_restrict_unprivileged_userns=1` only restricts *unprivileged*
  creators; ours is root).
- **`GidMappingsEnableSetgroups: true`** is required too: Go writes
  `setgroups deny` otherwise, and apt (dropping to `_apt`) plus apt inside
  nested containers fail with `setgroups ... Operation not permitted`.
- The image is **ID-mapped**, not chowned: the parent does `open_tree` +
  `mount_setattr(MOUNT_ATTR_IDMAP)` with the child's user namespace on the
  unpacked image, and uses that as the overlay lower. The shell prototype
  needed 572s to chown the same image; this is instant, and one unpacked
  image serves runners with different ranges.
- Upper dir, Docker dir and a delegated cgroup are chowned to the range's
  root (300000) by the parent; the network is a veth from the parent.
- `/sys` must be mounted **rw** in the runner: a nested privileged
  container mounts sysfs rw, and in a user namespace the kernel refuses a
  mount less restrictive than the one visible. Writes still fail: host-wide
  sysfs files belong to host root, which is unmapped here (`sys:write`).

## Result

Works: dockerd (overlayfs), nested and privileged containers, nested memory
limits, apt, bwrap in the runner and in a nested container, cgroup
delegation.

Refused (root in the runner tried): `mknod` (at the syscall now, not only on
open), kernel sysctls, sysrq, host-wide `/sys` files, module loading,
remounting `/sys` rw, mounting the host disk, debugfs. Files the runner's
root writes are owned by 300000 on the host.

## Not covered here

- Systemd unit / device policy, per-runner range allocation, the privilege
  helper path and sticky state: those are the implementation's, not the
  prototype's.
- `volumes.*` binds: host dirs owned by uid 1001 appear as nobody unless
  ID-mapped to the runner's namespace too (the same `open_tree` trick, as
  `internal/runtime/repovol_linux.go` does for Sysbox).

## Re-run

    # on a scratch host, as root; R holds lower/ = the unpacked runner image
    cp probe.sh $R/lower/probe.sh
    go build -o proto ./proto && ./proto $R
