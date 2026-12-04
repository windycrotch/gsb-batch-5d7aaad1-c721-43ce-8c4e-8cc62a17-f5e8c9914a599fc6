---
id: GHA-020
title: "RFC amendment (GHA-018, GHA-006): listen addresses detected (auto, default) for the DNS forwarder and the registry cache; DNS forwarder statistics"
state: DONE
owner: "dit-darius"
priority: high
depends: [GHA-018]
created: 2026-11-11
found-in: supervisor review of GHA-018 defaults - dns.listen / registryCache.listen hardcode 10.213.0.1, which is only right when the runner network got the first /24
---

# GHA-020 — Detected listen addresses; DNS statistics

## Context

- `dns.listen` (default `10.213.0.1:53`) and `registryCache.listen`
  (`10.213.0.1:5500`) must be the runner network's gateway IP: it is the only
  host address the runner firewall opens. The daemon refuses to start
  otherwise (`checkRunnerEndpoints`).
- The daemon already detects that IP (`netfw.Detect`: adopted network, or the
  first free /24 in 10.213.0.0/16 for a new one). The defaults ignore it: on
  a host where 10.213.0.0/24 is taken, the daemon creates the network on
  10.213.1.0/24 and then refuses to start because of its own default.
- The forwarder and the registry cache are separate unprivileged services
  without Docker access: they can't detect the address themselves.
- GHA-018's metrics cover queries, cache hits/misses, stale answers, AAAA
  filtering and upstream results/latency. Missing: what a runner actually
  waits for (end-to-end query latency), queries dropped by the forwarder,
  TCP and truncated replies, cache evictions/capacity, lookups in flight,
  the current upstream set and changes, and whether (and where) the
  forwarder is listening at all, which matters once the address is detected.

## Design

### `auto` listen addresses (default)

```yaml
dns:           {listen: auto}      # = auto:53;  or auto:<port>, or an explicit ip:port
registryCache: {listen: auto}      # = auto:5500
```

1. The daemon resolves `auto[:port]` to `<runner network gateway IP>:<port>`
   right after network detection, in every start path (root setup, `-check`,
   the unprivileged child, a non-root daemon), before the firewall rules,
   the endpoint check, runner specs and probes use it. An explicit `ip:port`
   is kept (and still checked against the gateway, as before).
2. The services start with only their control socket open when their
   listen is `auto`. The daemon announces the resolved address (and the
   runner subnet) on the control socket: `PUT /listen
   {"addr":"10.213.0.1:53","subnet":"10.213.0.0/24"}`; the service binds
   there (rebinds if it changed) and answers once bound. `GET /listen`
   shows it. Announcing the same address again is a no-op.
3. The daemon announces before its start probes, and again on every 30 s
   sync (a restarted service is bound again within 30 s).
4. The service remembers the last announced address in its systemd
   `StateDirectory` (`/var/lib/gha-dns/listen.json`,
   `/var/lib/gha-registry-cache/listen.json`) and binds it at start, so a
   service restart doesn't wait for the daemon. The daemon's announcement
   wins when it differs.
5. With an explicit listen the service binds at start, as before; an
   announcement of a different address rebinds it (the daemon is the
   source of truth for the runner network).
6. The DNS forwarder admits the announced subnet (no longer the guessed /24
   of the listen address) plus registered runners.
7. Until bound, runners use the fallback (DNS) or pull directly (registry
   cache), exactly as when the service is down.

Implementation: one small package (`internal/rebind`: bind on demand,
rebind, remember, control handler, announce client) used by both services
(Template Method: the service supplies its bind function).

### DNS statistics (segment `dns`)

| Series | Type | |
|---|---|---|
| `gha_scaleset_dns_query_duration_seconds{profile,scale_set,driver,source}` | histogram | received until answered, as the runner sees it; `source`: cache, upstream, stale, error |
| `gha_scaleset_dns_dropped_total{reason}` | counter | `overload` (inflight limit), `malformed` |
| `gha_scaleset_dns_tcp_queries_total`, `gha_scaleset_dns_truncated_total` | counter | queries over TCP; UDP replies truncated (client retries over TCP) |
| `gha_scaleset_dns_cache_capacity`, `gha_scaleset_dns_cache_evictions_total` | gauge, counter | LRU size and entries pushed out before expiry |
| `gha_scaleset_dns_upstream_inflight` | gauge | upstream lookups in flight (after coalescing) |
| `gha_scaleset_dns_upstream_info{upstream}` | gauge | 1 per server currently used |
| `gha_scaleset_dns_upstream_changes_total` | counter | changes of the upstream set (cache flushed) |
| `gha_scaleset_dns_listening{addr,source}` | gauge | 1 while bound; `source`: config, daemon, state; 0 + `addr=""` while waiting |
| `gha_scaleset_dns_start_time_seconds` | gauge | forwarder start (restarts) |
| `gha_scaleset_registry_cache_listening` | gauge | 1 while the registry cache is bound |

## Acceptance criteria

- [x] `auto`/`auto:<port>` accepted (schema, flags/env, validation), default
      for both; explicit `ip:port` unchanged.
- [x] Daemon resolves auto in every start path before firewall, endpoint
      check, runner specs, probes; test with a network on another subnet.
- [x] Services: control-only start with auto; bind on announce; rebind on
      change; remembered address restored at start; tests.
- [x] DNS statistics above, tests.
- [x] README (DNS, registry cache, deploy, operations, firewall), help,
      examples, schema descriptions; README/results wording of the GHA-018
      burst test as synthetic; units with StateDirectory.
- [x] `make gate`; deployed on bbb-invoices with `auto` (both services bound
      from the daemon's announcement; metrics visible).

## Completion
- Commit/PR: gha-scaleset 0.15.0 (a255390, plus the deploy follow-up commit).
- Date: 2026-11-11
- Notes: deployed on bbb-invoices with `registryCache.listen: auto` (was
  `10.213.0.1:5500`) and `dns.listen: auto` (default). Both services start
  unbound, bind 10.213.0.1:53 / :5500 on the daemon's announcement (source
  daemon), and after a service-only restart bind the remembered address
  (source state). New metrics visible (`dns_listening`, `dns_query_duration_seconds`,
  `registry_cache_listening`, ...). Coverage: rebind 96%, dnsfwd 90%, total 86.3%.
  Found during the deploy: (1) `install-registry-cache.sh` and
  `registry-cache-storage.sh` were committed without the executable bit
  (fixed); (2) the registry cache was down ~20 s (14:30:44-14:31:02):
  restarted with the 0.15 binary before its config copy was refreshed, and
  the copy (from 0.10) still had keys removed in 0.11.0. No runners were
  running. Upgrade note added (refresh copies before restarting).
