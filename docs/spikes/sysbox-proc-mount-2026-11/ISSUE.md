# Upstream issue draft: nestybox/sysbox

Filed 2026-11-12 as https://github.com/nestybox/sysbox/issues/1058 (rfc GHA-017).

---

**Title:** procfs mount fails with ENOENT after pivot_root into a fresh tmpfs (breaks bubblewrap `--proc`)

**Sysbox version:** CE 0.7.1 (`sysbox-runc --version`)
**Kernel / distro:** 6.8.0-147-generic, Ubuntu 24.04, Docker 29.x, cgroup v2

**What happens**

Inside a sysbox-runc container, `bwrap --die-with-parent --unshare-pid
--ro-bind / / --tmpfs /tmp --proc /proc --dev /dev -- true` fails:

```
bwrap: Can't mount proc on /newroot/proc: No such file or directory
```

and sysbox-fs logs:

```
sysbox-fs: Error during syscall mount processing ... (Error receiving first-child pid: EOF)
```

The same command works in a runc container (`--cap-add SYS_ADMIN`, seccomp
and AppArmor unconfined) on the same host, and on the host itself.

**Minimal reproducer** (`repro.c` in this directory, static, no bwrap):
new mount + pid namespaces, fresh tmpfs, `pivot_root` into it, recursive
bind of the old root to `/newroot`, then `mount("proc", "/newroot/proc",
"proc", ...)`. Only the pivot target differs between the modes.

```
gcc -static -O2 -o repro repro.c
docker run --rm --runtime sysbox-runc -v $PWD/repro:/repro:ro debian:bookworm-slim /repro tmpfs
docker run --rm --runtime sysbox-runc -v $PWD/repro:/repro:ro debian:bookworm-slim /repro bind
```

| runtime | pivot target | result |
|---|---|---|
| sysbox-runc | fresh tmpfs | `FAIL mount proc: No such file or directory` |
| sysbox-runc | bind of `/` | OK |
| runc | fresh tmpfs | OK |
| runc | bind of `/` | OK |

**Expected:** the procfs mount succeeds as under runc (bubblewrap, used by
e.g. Flatpak builds and sandboxed test fixtures, always pivots into a fresh
tmpfs).

**Impact:** every bubblewrap-based sandbox fails inside Sysbox containers
(observed: integration tests that start services under bwrap).
