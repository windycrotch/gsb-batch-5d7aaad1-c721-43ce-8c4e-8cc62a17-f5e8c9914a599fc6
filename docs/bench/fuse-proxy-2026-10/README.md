# FUSE volume proxy benchmark (2026-10)

Measures what routing a runner volume through a user-space FUSE proxy costs,
compared with today's direct bind mount. Input for
[GHA-001](../../../rfc/backlog/GHA-001-volume-retention.md) (retention
via a FUSE proxy). The proxy here is a benchmark-only loopback, not part of
gha-scaleset.

## Setup

| | |
|---|---|
| Host | bbb-invoices: KVM guest, 16 vCPU AMD EPYC, kernel 6.8.0-117 (Ubuntu 24.04), ext4 on `/dev/sda1` (`relatime`) |
| Runtime | Docker + `sysbox-runc` 0.7.1 CE, image `bbb-gha-runner:0.2.0` |
| Proxy | [`fuseprobe/`](fuseprobe/main.go): `hanwen/go-fuse/v2` v2.12.1 loopback, static, root on the host; `allow_other`, `default_permissions`, `nosuid,nodev`, `max_write` 1 MiB, attr/entry timeout 1s; shifts uids by the Sysbox base (165536) so runner uid 1001 sees `1001:1001` |
| Client | Python 3 inside a Sysbox runner as uid 1001; volume bind-mounted at `/mnt/v` |
| Compared | **direct**: host dir bind-mounted as today; **FUSE**: proxy mount bind-mounted |
| Rounds | two rounds each, direct and FUSE alternating |

Raw output: [`results-bbb-invoices-2026-10-30.txt`](results-bbb-invoices-2026-10-30.txt).

## Results

### Small files (the CI cache case)

20,000 × 1 KiB files in 200 dirs, no fsync. Seconds, two rounds.

| Operation | Direct | FUSE | Slower |
|---|---|---|---|
| create 20k files | 1.37 / 1.31 | 65.7 / 77.2 | ~50–60× |
| stat walk | 0.15 / 0.16 | 1.31 / 1.34 | ~9× |
| read all | 0.55 / 0.53 | 46.1 / 36.2 | ~70–85× |
| `tar c` | 0.41 / 0.39 | 51.2 / 65.4 | ~125–170× |
| `tar x` | 1.69 / 1.90 | 85.7 / 95.3 | ~50× |
| `rm -rf` 40k files | 1.45 / 1.55 | 46.9 / 58.5 | ~32–38× |
| per op: create / stat / unlink | 91–97 / 4 / 30–32 µs | 3.7–4.8 ms / 0.4–0.6 ms / 1.4–1.7 ms | ~40× / ~100× / ~50× |

### Large files

10 files per size, 1 MiB chunks. MiB/s, round 1 / round 2.

**Write, `fsync` after every file:**

| Size | Direct | FUSE | Slower |
|---|---|---|---|
| 0.5M | 85 / 48 | 43 / 40 | 1.2–2.0× |
| 1M | 138 / 86 | 47 / 53 | 1.6–2.9× |
| 5M | 241 / 189 | 87 / 106 | 1.8–2.8× |
| 10M | 301 / 245 | 95 / 126 | 1.9–3.2× |
| 50M | 293 / 314 | 101 / 126 | 2.5–2.9× |
| 200M | 242 / 331 | 79 / 117 | 2.8–3.1× |
| **all 2665 MiB** | **251 / 313** | **83 / 118** | **2.7–3.0×** |

**Write, one `syncfs` at the end** (no per-file fsync; the final sync is
included in the total):

| Size | Direct | FUSE | Slower |
|---|---|---|---|
| 0.5M | 521 / 413 | 76 / 37 | 6.9–11× |
| 1M | 339 / 491 | 129 / 75 | 2.6–6.6× |
| 5M | 364 / 565 | 173 / 171 | 2.1–3.3× |
| 10M | 397 / 552 | 197 / 193 | 2.0–2.9× |
| 50M | 440 / 554 | 178 / 218 | 2.5× |
| 200M | 429 / 604 | 171 / 210 | 2.5–2.9× |
| final `syncfs` | 2.80s / 1.65s | 0.01s / 0.01s | see note |
| **all 2665 MiB** | **295 / 432** | **173 / 207** | **1.7–2.1×** |

Note: through FUSE the final `syncfs` takes 0.01s because it syncs the FUSE
mount, not the backing ext4; the data was not flushed to disk at that point.
The "end" FUSE numbers are therefore page-cache-to-proxy speed, not durable
writes. A real proxy must forward `fsync`/`syncfs` to the backing filesystem
(go-fuse's loopback forwards per-file `fsync`, which is why the per-file run is
honest).

**Read** (same files; *cold* = page cache dropped on the host with
`POSIX_FADV_DONTNEED`; *warm* = read again right after):

| Size | Cold direct | Cold FUSE | Slower | Warm direct | Warm FUSE | Slower |
|---|---|---|---|---|---|---|
| 0.5M | 38–332 | 42–69 | 1–6× | 921–1565 | 84–168 | 8–18× |
| 1M | 201–295 | 72–121 | 2–3× | 1718–2487 | 213–248 | 7–12× |
| 5M | 392–434 | 95–194 | 2–4× | 2055–2971 | 213–296 | 8–12× |
| 10M | 353–531 | 127–169 | 2.5–4× | 1943–3449 | 262–323 | 7–13× |
| 50M | 428–593 | 124–221 | 2.5–4× | 2363–4479 | 197–316 | 10–14× |
| 200M | 566–693 | 120–160 | 4–5× | 3044–4675 | 199–341 | 13–15× |
| **all** | **517–648** | **126–159** | **~4×** | **2798–4495** | **208–327** | **~13×** |

Ranges cover all four runs (two `fsync` modes × two rounds).

### Warm reads with `FOPEN_KEEP_CACHE`

Same files, read twice, reporting the second read. `-keep-cache` makes the
proxy return `FOPEN_KEEP_CACHE` on open, so the kernel keeps the FUSE mount's
page cache between opens instead of dropping it.

| Size | FUSE default | FUSE keep-cache | Warm direct (for reference) |
|---|---|---|---|
| 0.5M | 165 | 206 | 921–1565 |
| 1M | 191 | 592 | 1718–2487 |
| 5M | 408 | 717 | 2055–2971 |
| 10M | 407 | 1148 | 1943–3449 |
| 50M | 326 | 2224 | 2363–4479 |
| 200M | 501 | 3040 | 3044–4675 |
| **all** | **446** | **2465** | **2798–4495** |

With keep-cache, warm reads of files ≥ 50M are close to direct speed; small
files still pay the per-open round trip.

### Why: wakeup latency on this host

Pipe ping-pong between two processes (each FUSE request needs at least two
such wakeups):

| | p50 | p90 | p99 |
|---|---|---|---|
| bbb-invoices, unpinned | 91 µs | 622 µs | 1785 µs |
| bbb-invoices, both on one vCPU | 18 µs | 21 µs | 76 µs |
| workstation (bare metal), for comparison (earlier run) | 3.8 µs | 5.1 µs | 12.8 µs |

On the workstation the same stock go-fuse loopback was only ~5–10× slower
than direct for small files (create 100 µs vs 11 µs), so the small-file
penalty is mostly this VM's cross-CPU wakeup cost, not FUSE as such. Results
on other hosts will differ; rerun before relying on these numbers.

## Conclusions

- **Small files are the problem:** 30–170× slower here. Per-file operations
  (create, open, stat, unlink) each cost one or more proxy round trips at
  0.4–5 ms. CI caches like `node_modules`, Go module and build caches are
  exactly this shape.
- **Large files are tolerable:** durable writes ~3× slower (fsync per file)
  or ~2× slower (one sync at the end); cold reads ~4× slower.
- **Warm reads need `FOPEN_KEEP_CACHE`:** without it ~13× slower; with it,
  close to direct for large files. Safe for a retention proxy because only the
  proxy and its sweep change files (the sweep must invalidate what it deletes).
- **Read-mostly consumers should not go through the proxy at all** if the
  retention policy allows it (see GHA-001: direct mounts for jobs that don't
  need tracking).

## Reproduce

```sh
# on a Sysbox host, with an unused scratch dir; needs sudo, docker, /dev/fuse, python3
scripts/run.sh /srv/gha-bench bbb-gha-runner:0.2.0
# without Go on the host: build fuseprobe elsewhere and pass it in
cd fuseprobe && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fuseprobe .
FUSEPROBE=./fuseprobe ../scripts/run.sh /srv/gha-bench bbb-gha-runner:0.2.0
```

`run.sh` creates and removes the scratch dir, mounts and unmounts the probe,
and runs everything in throwaway containers; it touches no gha-scaleset state.
Takes ~20 minutes on bbb-invoices.

| Script | Measures |
|---|---|
| [`scripts/smallfiles.py`](scripts/smallfiles.py) | 20k × 1 KiB create/stat/read/tar/rm + per-op latency |
| [`scripts/files.py`](scripts/files.py) | 10 × {0.5,1,5,10,50,200} MiB write (`--fsync=each\|end\|none`) and read |
| [`scripts/evict.py`](scripts/evict.py) | drop page cache of files (host side) for cold reads |
| [`scripts/pingpong.py`](scripts/pingpong.py) | cross-process wakeup latency |
