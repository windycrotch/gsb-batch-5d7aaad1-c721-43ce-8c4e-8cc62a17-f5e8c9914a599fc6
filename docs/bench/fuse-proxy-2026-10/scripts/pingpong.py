#!/usr/bin/env python3
"""Cross-process wakeup latency: pipe ping-pong between parent and child.

usage: pingpong.py <label>     (taskset -c N pingpong.py ... to pin both)

Every FUSE request costs at least two such wakeups (kernel -> proxy ->
kernel), so this bounds per-operation FUSE latency on a host.
"""
import os
import sys
import time

N = 5000
r1, w1 = os.pipe()
r2, w2 = os.pipe()
if os.fork() == 0:
    for _ in range(N):
        os.read(r1, 1)
        os.write(w2, b"x")
    os._exit(0)
ts = []
for _ in range(N):
    t = time.perf_counter_ns()
    os.write(w1, b"x")
    os.read(r2, 1)
    ts.append(time.perf_counter_ns() - t)
os.wait()
ts.sort()
print("%-20s pipe round trip us: p50=%.1f p90=%.1f p99=%.1f"
      % (sys.argv[1] if len(sys.argv) > 1 else "", ts[N // 2] / 1e3, ts[N * 9 // 10] / 1e3, ts[N * 99 // 100] / 1e3))
