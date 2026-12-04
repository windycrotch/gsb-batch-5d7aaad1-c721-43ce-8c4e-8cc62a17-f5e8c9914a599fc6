#!/usr/bin/env python3
"""DNS burst probe (rfc GHA-018), run inside a runner container.

Resolves N names x R rounds with T threads through the container's resolver
(getaddrinfo, AF_UNSPEC, like Go/curl/rustup) and counts per lookup:
  both   - IPv4 and IPv6 addresses
  v4     - IPv4 only
  v6only - IPv6 only although the name has IPv4 (the bug: connect -> ENETUNREACH)
  fail   - lookup error
  slow   - lookups slower than 2 s (stub retries)
Prints one JSON line.
"""
import json, socket, sys, time
from concurrent.futures import ThreadPoolExecutor

NAMES = ["github.com", "api.github.com", "objects.githubusercontent.com", "ghcr.io", "registry-1.docker.io",
         "auth.docker.io", "production.cloudflare.docker.com", "pypi.org", "files.pythonhosted.org",
         "registry.npmjs.org", "static.rust-lang.org", "index.crates.io", "proxy.golang.org", "dl.google.com",
         "www.google.com", "deb.debian.org", "archive.ubuntu.com", "cdn.jsdelivr.net", "nodejs.org", "quay.io"]
rounds = int(sys.argv[1]) if len(sys.argv) > 1 else 20
threads = int(sys.argv[2]) if len(sys.argv) > 2 else 64

def one(name):
    t = time.monotonic()
    try:
        fams = {ai[0] for ai in socket.getaddrinfo(name, 443, 0, socket.SOCK_STREAM)}
        r = "both" if socket.AF_INET in fams and socket.AF_INET6 in fams else "v4" if socket.AF_INET in fams else "v6only"
    except OSError:
        r = "fail"
    return r, time.monotonic() - t

out = {"both": 0, "v4": 0, "v6only": 0, "fail": 0, "slow": 0, "n": 0}
lat = []
t0 = time.monotonic()
with ThreadPoolExecutor(threads) as ex:
    for r, d in ex.map(one, NAMES * rounds):
        out[r] += 1; out["n"] += 1; lat.append(d)
        if d > 2: out["slow"] += 1
lat.sort()
out["p50_ms"] = round(lat[len(lat)//2] * 1000, 1)
out["p95_ms"] = round(lat[int(len(lat)*.95)] * 1000, 1)
out["max_ms"] = round(lat[-1] * 1000, 1)
out["secs"] = round(time.monotonic() - t0, 1)
out["resolv"] = open("/etc/resolv.conf").read().split("nameserver")[1].split()[0] if "nameserver" in open("/etc/resolv.conf").read() else "?"
print(json.dumps(out))
