#!/usr/bin/env python3
"""Large-ish file benchmark: N files per size, written or read sequentially.

usage: files.py <dir> write|read [--fsync=each|end|none] [--n=10]

  write  writes N files per size from a 1 MiB random buffer.
         --fsync=each  fsync every file before closing it (default)
         --fsync=end   no per-file fsync; one syncfs() of the volume after the
                       last file, included in the timing (shown as its own line)
         --fsync=none  never sync (page cache only; for reference)
  read   reads every file in 1 MiB chunks (unbuffered).

Prints one line per size: total MiB, wall time, MiB/s, per-file p50/max.
"""
import ctypes
import os
import sys
import time

SIZES = [("0.5M", 512 << 10), ("1M", 1 << 20), ("5M", 5 << 20),
         ("10M", 10 << 20), ("50M", 50 << 20), ("200M", 200 << 20)]
CHUNK = 1 << 20


def syncfs(path):
    libc = ctypes.CDLL(None, use_errno=True)
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        if libc.syncfs(fd) != 0:
            raise OSError(ctypes.get_errno(), "syncfs")
    finally:
        os.close(fd)


def main():
    root, phase = sys.argv[1], sys.argv[2]
    opts = dict(a[2:].split("=", 1) for a in sys.argv[3:] if a.startswith("--"))
    mode, n = opts.get("fsync", "each"), int(opts.get("n", "10"))
    d = os.path.join(root, "bb")
    os.makedirs(d, exist_ok=True)
    buf = os.urandom(CHUNK)
    t_all = time.perf_counter()
    for name, size in SIZES:
        lat = []
        t0 = time.perf_counter()
        for i in range(n):
            p = os.path.join(d, "%s-%d" % (name, i))
            t1 = time.perf_counter()
            if phase == "write":
                with open(p, "wb") as f:
                    left = size
                    while left:
                        k = min(CHUNK, left)
                        f.write(buf[:k])
                        left -= k
                    f.flush()
                    if mode == "each":
                        os.fsync(f.fileno())
            else:
                with open(p, "rb", buffering=0) as f:
                    while f.read(CHUNK):
                        pass
            lat.append(time.perf_counter() - t1)
        el = time.perf_counter() - t0
        mib = size * n / 2**20
        lat.sort()
        print("%-5s %-5s %-4s x%d %7.1f MiB %7.2fs %8.1f MiB/s  p50 %7.1fms max %7.1fms"
              % (phase, name, mode if phase == "write" else "-", n, mib, el, mib / el,
                 lat[n // 2] * 1e3, lat[-1] * 1e3))
    if phase == "write" and mode == "end":
        t = time.perf_counter()
        syncfs(d)
        print("write sync  end  syncfs %.2fs" % (time.perf_counter() - t))
    total = time.perf_counter() - t_all
    mib = sum(s for _, s in SIZES) * n / 2**20
    print("%-5s TOTAL %-4s %7.1f MiB %7.2fs %8.1f MiB/s"
          % (phase, mode if phase == "write" else "-", mib, total, mib / total))


if __name__ == "__main__":
    main()
