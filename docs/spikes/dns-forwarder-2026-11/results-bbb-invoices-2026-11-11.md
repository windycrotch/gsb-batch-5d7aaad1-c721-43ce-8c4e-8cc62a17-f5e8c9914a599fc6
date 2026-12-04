# Runner DNS forwarder: live check on bbb-invoices, 2026-11-11 (rfc GHA-018)

> **What these numbers are.** A synthetic burst test, not CI traffic:
> `burst.py` resolves the same 20 hostnames over and over (3 000 lookups per
> container, 128 threads, ~9 s), in plain `runc` containers on `gha-ci`
> (not Sysbox runners). The load was raised until the reported symptom
> appeared (1 container x 64 threads showed nothing), and repeating 20 names
> makes the cache hit rate unrealistically high. So: the symptom is real
> under bursts and the forwarder removes it; how often real jobs hit it is
> for the `dns` metrics to show. The "after" runs went to a test forwarder
> on port 5353 (DNAT inside the test container), not the deployed one.

Host: systemd-resolved stub; uplinks `192.0.2.10`, `192.0.2.11` (+ one
IPv6, not usable by runners). Docker 29.1.2, Sysbox, runner network `gha-ci`
(10.213.0.0/24). gha-scaleset 0.14.0, runner image `bbb-gha-runner:0.7.0`.

## Reproduction of the reported failure (before)

`burst.py 150 128` in 4 runner containers at once (12 000 `getaddrinfo`
lookups of 20 common CI hosts, AF_UNSPEC like Go/curl/rustup), Docker's
embedded DNS -> host stub -> uplinks:

| run | both | v4 | **v6only** | fail | slow (>2 s) | p95 | max |
|---|---|---|---|---|---|---|---|
| 1 | 2343 | 614 | **14** | 29 | 177 | 4014 ms | 8097 ms |
| 2 | 2355 | 602 | **16** | 27 | 168 | 4012 ms | 8042 ms |
| 3 | 2369 | 600 | **9** | 22 | 95 | 96 ms | 8111 ms |
| 4 | 2345 | 606 | **17** | 32 | 181 | 4013 ms | 8113 ms |

`v6only` = the name has IPv4 but the program got only IPv6 addresses: the
"connect: network is unreachable" (errno 101) jobs saw. dockerd logged
`[resolver] failed to query external DNS server ... i/o timeout` against
`127.0.0.53:53` (the host stub) for the lost queries. Light load (1 runner,
64 threads) showed nothing; the failure needs bursts, as reported.

## Through the forwarder (after)

Same burst, test forwarder on the bridge IP:5353 (first build: one UDP socket):
`v6only 0` but `fail 55..77`, p95 ~4 s: the socket's receive buffer
overflowed (host `RcvbufErrors` +24 000). Fixed (one SO_REUSEPORT socket per
CPU, 4 MiB buffers, pooled read buffers), same burst:

| run | v4 | v6only | fail | slow | p95 | max |
|---|---|---|---|---|---|---|
| 1 | 3000 | 0 | 0 | 0 | 206 ms | 468 ms |
| 2 | 3000 | 0 | 0 | 13 | 207 ms | 5021 ms |
| 3 | 3000 | 0 | 0 | 8 | 215 ms | 5010 ms |
| 4 | 3000 | 0 | 0 | 1 | 220 ms | 5007 ms |

Baseline re-run right after (A/B, same minute): v6only 14..24, fail 28..39.
Forwarder stats for the 12 000 lookups: 33 504 cache hits, 96 misses, **41
upstream queries** (all ok, 17 ms avg), 55 coalesced; 9 600 AAAA answers
filtered (`onlyIfNoA`). The few 5 s outliers are client-side (glibc stub
retry after a lost packet inside the runner), not the forwarder (not
verified).

## Container paths (runner image 0.7.0, `GHA_RUNNER_DNS` set)

| path | resolver | result |
|---|---|---|
| runner (steps) | 127.0.0.11 -> forwarder | github.com ok; www.google.com families `['AF_INET']` |
| `docker run` (default bridge) | `nameserver 10.213.0.1` (+ fallback) | ok; AAAA for www.google.com empty |
| user network (compose style) | embedded DNS -> forwarder | ok |
| `docker run --dns 1.1.1.1` | 1.1.1.1 | AAAA answered (9 addresses): the job's own choice is not intercepted |
| forwarder stopped | fallback 192.0.2.10 | resolves in 21 ms (REJECT, no timeout) |

## Found and fixed during the deploy

1. Single UDP socket dropped queries under the burst -> per-CPU
   SO_REUSEPORT sockets, 4 MiB receive buffers.
2. The daemon's start probe from the host was REFUSED: Docker masquerades
   traffic from the runner subnet not leaving the bridge, so even a query
   bound to 10.213.0.1 arrives from the host's public IP. The forwarder now
   answers the host's own addresses for the probe name (`github.com A`)
   only; the unit allows AF_NETLINK (read-only address listing).
3. The drift check needs to read iptables, which the unprivileged daemon
   can't: it reports "unknown" (gauge absent, one info line) instead of a
   false "rule missing". Runners that can't reach the forwarder show up as
   `gha_scaleset_dns_silent_clients` instead.

Scripts: [burst.py](burst.py).
