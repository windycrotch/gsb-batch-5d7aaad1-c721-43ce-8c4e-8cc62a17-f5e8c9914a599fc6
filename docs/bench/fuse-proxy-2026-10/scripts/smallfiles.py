#!/usr/bin/env python3
"""Small-file benchmark (the 'CI cache' case).

usage: smallfiles.py <dir> [--dirs=200] [--per=100] [--size=1024]

Creates dirs*per files of --size bytes, then times: stat walk, read all,
tar c, tar x, rm -rf. Also prints per-operation latency for 3000 files
(create, stat, unlink). No fsync: this measures metadata/round-trip cost.
"""
import os
import shutil
import subprocess
import sys
import time


def timed(label, fn):
    t = time.perf_counter()
    fn()
    print("%-26s %7.2fs" % (label, time.perf_counter() - t))


def main():
    root = sys.argv[1]
    opts = dict(a[2:].split("=", 1) for a in sys.argv[2:] if a.startswith("--"))
    dirs, per, size = int(opts.get("dirs", 200)), int(opts.get("per", 100)), int(opts.get("size", 1024))
    base = os.path.join(root, "sf")
    shutil.rmtree(base, ignore_errors=True)
    os.makedirs(base)
    os.chdir(base)
    data = b"x" * size

    def create():
        os.mkdir("m")
        for d in range(dirs):
            os.mkdir("m/%d" % d)
            for f in range(per):
                with open("m/%d/%d" % (d, f), "wb") as fh:
                    fh.write(data)

    def walk():
        for dp, _, fs in os.walk("m"):
            for f in fs:
                os.stat(os.path.join(dp, f))

    def readall():
        for dp, _, fs in os.walk("m"):
            for f in fs:
                with open(os.path.join(dp, f), "rb") as fh:
                    fh.read()

    n = dirs * per
    timed("create %dk x %dB" % (n // 1000, size), create)
    timed("stat walk", walk)
    timed("read all", readall)
    timed("tar c", lambda: subprocess.run(["tar", "cf", "../sf.tar", "m"], check=True))
    timed("tar x", lambda: (os.mkdir("x"), subprocess.run(["tar", "xf", "../sf.tar", "-C", "x"], check=True)))
    timed("rm -rf (%dk files)" % (2 * n // 1000), lambda: (shutil.rmtree("m"), shutil.rmtree("x")))
    os.unlink("../sf.tar")

    os.mkdir("lat")
    k = 3000
    t = time.perf_counter()
    for i in range(k):
        with open("lat/%d" % i, "wb") as fh:
            fh.write(data)
    c = time.perf_counter() - t
    t = time.perf_counter()
    for i in range(k):
        os.stat("lat/%d" % i)
    s = time.perf_counter() - t
    t = time.perf_counter()
    for i in range(k):
        os.unlink("lat/%d" % i)
    u = time.perf_counter() - t
    print("per-op (3000 files)        create %.0fus  stat %.0fus  unlink %.0fus"
          % (c / k * 1e6, s / k * 1e6, u / k * 1e6))
    os.chdir(root)
    shutil.rmtree(base)


if __name__ == "__main__":
    main()
