# rfc GHA-026 phase 3: runner.sandbox live (bbb-invoices, 2026-11-12)

`tmpMB: 64, tmpNoexec: true, shmMB: 128, readOnly: [/etc/ssl/certs]`
(host also `host.runMB: 32`), started through the real code paths
(Docker adapter; host backend with the sandbox helper), probed inside:

| | sysbox-runc | runc (confined) | host |
|---|---|---|---|
| /tmp | 64M tmpfs, noexec | 64M tmpfs, noexec | 64M tmpfs, noexec |
| exec from /tmp | denied | denied | denied |
| /dev/shm | 128M | 128M | 128M |
| /run | - | - | 32M |
| write /etc/ssl/certs | Read-only file system | Read-only file system | Read-only file system |
| write /etc | allowed | allowed | allowed |

Found and fixed on the way: the host runtime ignored the spec's
Entrypoint override (containers honour it).
