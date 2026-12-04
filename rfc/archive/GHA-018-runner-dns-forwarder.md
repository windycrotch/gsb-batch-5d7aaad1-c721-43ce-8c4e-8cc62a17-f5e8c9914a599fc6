---
id: GHA-018
title: Runner DNS forwarder - caching, retrying, IPv6-aware resolver on the runner bridge, configured per runner config
state: DONE
owner: "dit-darius"
priority: high
depends: [GHA-009, GHA-017]
created: 2026-11-11
found-in: bbb-invoices, 2026-11 (Marius) - jobs fail with "Network is unreachable" (errno 101) while the network is fine
---

# GHA-018 — Runner DNS forwarder

> **Status: done** (0.14.0, deployed on bbb-invoices 2026-11-11). All §9
> questions decided by the supervisor on 2026-11-11.

## 1. Context

### Reproduction (bbb-invoices, reported 2026-11)

> Host facts checked 2026-11-11: the host runs systemd-resolved (stub
> 127.0.0.53). Its uplink servers are `192.0.2.10`, `192.0.2.11` (+ an
> IPv6 one) in `/run/systemd/resolve/resolv.conf`, which is what Docker and
> `netfw` forward to. Tailscale DNS (100.100.100.100, `~ts.net`) is also
> configured there and must not be an upstream (runners can't reach
> 100.64/10). The report below names dhcpcd and `192.0.2.99`; the spike
> re-measures against the actual upstreams.

Jobs fail sporadically with `connect: network is unreachable` (Go:
Docker/BuildKit; hyper: rustup) although the internet is reachable.

1. Every runner resolves names through Docker's embedded DNS (`127.0.0.11`
   in the runner's `/etc/resolv.conf`). It forwards to the Docker daemon's
   upstream DNS, which is the host's `/etc/resolv.conf`. dhcpcd writes **one**
   server there, the Hoster B resolver `192.0.2.99`. So there is no cache, and
   the only other server is that same resolver.
2. When many lookups happen at once, that resolver drops or refuses some of
   them. On the host, lookups sometimes stall for exactly 5 s, and glibc
   retries quietly.
3. Programs send A and AAAA queries in parallel. If the A answer is lost and
   the AAAA answer arrives, the program gets only IPv6 addresses.
4. The runner network is IPv4-only (`netfw` refuses IPv6 on it, PROJECT.md
   invariant 6), so every IPv6 connect fails at once with ENETUNREACH.
   Go and hyper report the first address's error, so the real cause (a
   missing IPv4 answer) is hidden.

### What exists

- `internal/netfw` finds the host's upstream DNS (systemd-resolved, else
  `/etc/resolv.conf` without loopback stubs, else Docker's `dns`) and lets
  runners reach port 53 on those servers. Everything else private is rejected
  (GHA-009). Host ports opened to runners are **TCP only**
  (`netfw.Rules` `hostPorts`); today that is the registry cache port.
- `runtime.hostConfig` sets no DNS. The runner image's private dockerd
  writes no `dns` into its `daemon.json` (`image/entrypoint.sh`). Containers
  a job starts inherit Docker's defaults inside the runner, and I haven't
  verified what those are for each kind of container (§8 spike).
- Prior art to mirror: the registry cache (GHA-006/007/010) is a separate,
  unprivileged service (`gha-scaleset registry-cache`). It listens on the
  runner bridge IP and the daemon talks to it over a control socket
  (per-runner registration, periodic full sync). Its stats are a `/metrics`
  segment and `-check` probes it.

## 2. Goal

1. **By default, every DNS lookup a job makes goes through a forwarder that
   gha-scaleset runs.** That includes plain steps, `container:` jobs,
   `services:`, `docker run`, builds and compose. The forwarder caches,
   retries across upstream servers and never hands out a half answer.
2. **IPv6 is restricted at the DNS level**, so a lost A answer can't turn
   into an IPv6-only answer. Names that only have IPv6 addresses still resolve
   (configurable).
3. **It forwards to the host's resolvers** (what the host itself uses) unless
   configured otherwise.
4. **Per runner config** (root and `aux.<name>`): whether runners use the
   forwarder, the fallback, and the AAAA policy. **Host-wide** (root only):
   the service, the upstreams and how they are queried, and the cache (§9 Q5:
   the forwarder can't safely tell runners apart, so nothing that decides
   *what a name resolves to* differs between runner configs).
5. **Opt-outs stay possible:** the config can turn it off per runner config,
   and a job can still use another DNS server on purpose: its own
   `/etc/resolv.conf`, `--dns`, compose `dns:`, DoH. The forwarder is a
   default, not a trap: no port-53 interception or DNAT.

## 3. Scope

In:
- Forwarder core (`internal/dnsfwd`): cache, request coalescing, upstream
  retry/failover, TCP fallback, serve-stale, AAAA policy, per-profile settings.
- Service: `gha-scaleset dns` + `deploy/gha-dns.service` + install/upgrade
  steps, control socket, stats.
- Daemon wiring: runner container DNS, the runner's own dockerd
  (`daemon.json` `dns`), client registration, `-check` probe, firewall host
  port 53/udp+tcp, metrics segment `dns`.
- Config, schema, flags/env, examples, README, PROJECT.md invariant 6 update.
- Spike and live check on bbb-invoices, including reproducing the failure
  before and after.

Out (possible follow-ups):
- IPv6 egress for runners. The runner network is IPv4-only by design today, so
  no job can reach IPv6 addresses whatever DNS returns. Proposed as its own
  ticket if wanted (§9 Q8).
- DoT/DoH upstreams (the `Upstream` port allows adding them later).
- Per-runner query rate limits; query logging beyond debug level; blocklists.
- `runner.dns.use: servers` (pointing runners at fixed resolvers without the
  forwarder). `upstreams` covers the need.

## 4. Design

### 4.1 Components

```text
runner container ──(udp/tcp 53, src = runner IP)──▶ gha-dns  (10.213.0.1:53, host)
  steps: 127.0.0.11 (Docker embedded DNS) ─┐          │ client IP → profile (control socket)
  job containers / builds: own dockerd     ├─────────▶│ cache → coalesce → upstreams (retry,
     daemon.json "dns": [10.213.0.1]  ─────┘          │  failover, TCP on TC) → AAAA policy
                                                      ▼
                                       upstreams (host-wide): "host" (= /etc/resolv.conf) or ip[:port]
gha-scaleset daemon ──control socket──▶ gha-dns: PUT/DELETE /clients/{ip} {profile, aaaa}, PUT /clients (sync), GET /stats
```

- **Separate service, like the registry cache.** It parses input from every
  runner, so it runs as its own unprivileged user `gha-dns`. The unit grants
  `AmbientCapabilities=CAP_NET_BIND_SERVICE` and nothing else.
  `RestrictAddressFamilies=AF_INET AF_UNIX` means it can't even speak IPv6.
  It binds with `IP_FREEBIND`, so its start order relative to Docker and the
  daemon doesn't matter. A daemon restart doesn't interrupt DNS.
- **Runners use it through Docker's own mechanisms.**
  - `HostConfig.DNS` points the runner container's embedded DNS at it.
  - The runner's own dockerd gets `"dns": [...]` in `daemon.json`, through a
    new env var `GHA_RUNNER_DNS` that the entrypoint reads. That covers
    `container:` jobs, services, `docker run`, builds and compose inside the
    job.
  - Older runner images ignore the env var. Only their nested containers then
    keep today's behaviour; the runner's own steps are still covered.
    No image contract bump: the env var is optional.
- **Fallback when it's down** (`runner.dns.fallback`, §9 Q2). The container's
  DNS list is `[forwarder, <host upstreams that runners may reach>]`. Docker's
  embedded DNS tries the next server when one is unreachable. The firewall
  *rejects* (not drops) traffic to a closed host port, so failover is quick.
  A dead or missing forwarder therefore degrades to today's behaviour instead
  of breaking all DNS. Whether failover also happens on SERVFAIL/REFUSED is
  verified in the spike.
- **No interception.** A job that writes its own `/etc/resolv.conf` or uses
  `--dns 1.1.1.1` reaches that server directly. The firewall already allows
  public resolvers, and the detected host upstreams stay allowed as today.

### 4.2 Resolution pipeline (per query)

1. **Admit:** source in the runner subnet, else REFUSED. The client IP is
   mapped to its runner config through the daemon's registrations, only to
   pick the AAAA policy and the metrics labels. An unknown IP (e.g. the
   milliseconds between container start and registration) gets the root
   runner config's AAAA policy and is counted (`unknown_clients_total`).
   A job that fakes another runner's IP only changes which of those two
   things apply to its *own* queries (§6).
2. **Cache lookup**, one cache for everyone, keyed by (qname lowercased,
   qtype, qclass, DO bit). Answers are cached raw. The AAAA policy is applied
   on the way out, so runner configs with different policies share entries
   and changing a policy needs no flush.
3. **Coalesce:** identical in-flight queries share one upstream query
   (single flight). This removes the bursts that trigger the upstream's
   drops.
4. **Upstream exchange (Strategy `Upstream`, registry: `udp`, `tcp`):**
   - `dns.timeout` per attempt, `dns.attempts` in total, rotating across
     `dns.upstreams` with backoff.
   - A truncated UDP answer is retried over TCP.
   - SERVFAIL/REFUSED/timeouts count as failures and move on to the next
     attempt.
   - The total time stays under ~4 s, below typical stub timeouts (glibc 5 s).
5. **Failure:** if every attempt fails and an expired entry exists within
   `serveStale`, answer from it with TTL 30 s (RFC 8767). Else SERVFAIL.
   Never a partial answer.
6. **AAAA policy (Strategy `AAAAPolicy`, registry):**

   | `aaaa` | Behaviour |
   |---|---|
   | `onlyIfNoA` (default, §9 Q3) | AAAA answered only for names with **no** A record. The forwarder resolves A itself (cached, retried). A exists → NOERROR without AAAA records (the CNAME chain is kept). A lookup failed → SERVFAIL (not the AAAA). Same idea as BIND's `filter-aaaa-on-v4`. IPv6-only names still resolve. |
   | `strip` | AAAA always NOERROR/NODATA (dnsmasq `filter-AAAA`). |
   | `pass` | Unchanged (today's behaviour, including the bug). |

   Under `onlyIfNoA`/`strip`, `ipv6hint` is also removed from HTTPS/SVCB
   answers (recent curl and browsers use them; verified in the spike).
   Filtered answers drop RRSIGs. A client that validates DNSSEC itself
   (rare in CI; glibc doesn't) sees an unvalidated answer and should use
   `pass`.
7. **Reply:** TTLs reduced by the time spent in the cache, the query ID
   restored, the EDNS0 UDP size capped at 1232, TC set if the answer exceeds
   the client's UDP size. `ANY` is answered minimally (RFC 8482).

### 4.3 Cache

- LRU, `dns.cache.maxEntries` (memory bound; the cost per entry is measured
  and documented).
- TTL clamped to `[dns.cache.minTTL, dns.cache.maxTTL]`. Negative answers are
  cached for the SOA minimum (RFC 2308), capped at `dns.cache.negativeTTL`.
- Upstream `host` re-reads `/etc/resolv.conf` when it changes (mtime, checked
  every 30 s; dhcpcd rewrites it). When the server set changes, the cache is
  flushed (logged).

### 4.4 Configuration

Host-wide (root only, like `registryCache.*`; §9 Q5):

```yaml
dns:
  enabled: true                       # §9 Q1
  listen: 10.213.0.1:53               # runner bridge IP (checked like registryCache.listen), udp+tcp
  control: /run/gha-dns/control.sock
  upstreams: [host]                   # "host" = what the host uses (/etc/resolv.conf, loopback stubs allowed), or ip[:port] (IPv4)
  timeout: 1s                         # per upstream attempt
  attempts: 3                         # per query, across upstreams
  cache:
    maxEntries: 50000
    minTTL: 0s
    maxTTL: 1h
    negativeTTL: 5m
    serveStale: 1h                    # 0 = never answer from expired entries
  checkInterval: 2m                   # firewall drift check (§4.5, §9 Q4)
```

Per runner config (root and `aux.<name>`; inherited, freely overridable):

```yaml
runner:
  dns:
    use: forwarder        # forwarder | host (Docker's default resolvers, as before)
    fallback: true        # also list the reachable host upstreams after the forwarder (§9 Q2)
    aaaa: onlyIfNoA       # onlyIfNoA | strip | pass (§9 Q3)
```

- As always, every key is also a flag and an env var
  (`--aux.gloss.runner.dns.aaaa strip`,
  `GHA_SCALESET_DNS_UPSTREAMS=host,9.9.9.9`).
- Validation:
  - Upstreams must be IPv4 literals or `host`; hostnames are refused, as in
    `network.allow`.
  - `use: forwarder` requires `dns.enabled`.
  - `listen` must be the runner network's gateway IP (`-check`).
- **Platforms:** the forwarder needs the runner bridge on the same host
  (Linux). Where the capability model says it isn't available (macOS
  driving a VM's Docker, example 11), the default is `use: host`, and
  `use: forwarder` is refused at config load, never at job time (GHA-003
  rule 1).
- If the only upstream is a single server (bbb-invoices today), the service
  logs a warning at start. No public resolvers are added on the operator's
  behalf.

### 4.5 Firewall (netfw)

- `hostPorts` become `{port, proto}`. With `dns.enabled`, the gateway IP gets
  53/udp and 53/tcp in `GHA-CI-IN`.
- Forward-chain DNS rules (detected upstreams) stay, so jobs that pick
  their own DNS and the fallback keep working.
- Interaction with [GHA-015](GHA-015-shared-firewall-chain-ownership.md): a
  second daemon on the same runner network without `dns.enabled` rewrites
  `GHA-CI-IN` and removes the port-53 rules. With `fallback: true` runners
  then silently degrade to direct DNS (fast, because of REJECT).
- **Drift check (§9 Q4):** every `dns.checkInterval` the daemon compares the
  installed port-53 rules in `GHA-CI-IN` with what its config generates.
  A missing rule logs one WARN when it disappears (and one INFO when it is
  back) and sets `gha_scaleset_dns_firewall_ok 0`. It does not re-add rules:
  who owns the chain is GHA-015's decision. The check lives in `netfw`
  (compare installed vs generated for a given rule subset), so GHA-015 can
  extend it to the whole chain.

### 4.6 Daemon wiring

- `runtime.Spec` gains `DNS []string`. `hostConfig` sets `HostConfig.DNS`,
  and `Start` adds `GHA_RUNNER_DNS` (comma-separated).
- After `ContainerStart`, the daemon reads the runner's IP on the runner
  network. It registers it with the forwarder (`PUT /clients/{ip}`: the
  profile's metrics ID and its `aaaa` policy) and unregisters it on removal. Every 30 s it does a full sync
  of all live runners (re-adoption, forwarder restarts), mirroring
  `cacheLink`.
- At start (and with `-check`), the daemon resolves a probe name through the
  forwarder (`github.com` A; checks that AAAA follows the policy). If the
  forwarder is down: with `fallback`, a warning (runners still start); without
  it, the same warning, and starts proceed (DNS may fail). The `dns_up`
  metric shows the state.

### 4.7 Metrics (segment `dns`, from the control socket on each scrape)

Profile labels as in GHA-017 (`profile` = `root` | aux name, `scale_set`,
`driver`). `qtype` is a fixed set (A, AAAA, CNAME, HTTPS, MX, PTR, SRV,
TXT, other).

| Series | Type |
|---|---|
| `gha_scaleset_dns_up` | gauge |
| `gha_scaleset_dns_firewall_ok` | gauge (drift check, §4.5) |
| `gha_scaleset_dns_queries_total{profile,scale_set,driver,qtype,rcode}` | counter |
| `gha_scaleset_dns_cache_hits_total{…profile…}`, `…_cache_misses_total` | counter |
| `gha_scaleset_dns_stale_served_total{…profile…}` | counter |
| `gha_scaleset_dns_aaaa_filtered_total{…profile…}` | counter |
| `gha_scaleset_dns_upstream_queries_total{upstream,result}` (`ok,timeout,servfail,refused,truncated,error`) | counter |
| `gha_scaleset_dns_upstream_duration_seconds{upstream}` | histogram |
| `gha_scaleset_dns_cache_entries` | gauge |
| `gha_scaleset_dns_unknown_clients_total` | counter |

### 4.8 Ports and dependencies (DEVELOPMENT.md §2)

- Ports in `internal/dnsfwd`: `Upstream` (exchange one message), `AAAAPolicy`
  (filter one answer), `ClientMap` (IP → runner config ID + AAAA policy),
  `Clock`. Policies and
  upstream kinds are registries, so adding DoT/DoH or another AAAA mode is a
  new type plus registration.
- DNS parsing: `golang.org/x/net/dns/dnsmessage` (Go project; `x/net` is
  already in the module graph), promoted to a direct dependency. Rejected:
  `miekg/dns` (a new third-party module; we need only the message codec);
  running unbound/dnsmasq (their configs would be one more managed artifact,
  and per-runner-config AAAA policy plus metrics labels need the client map
  anyway).

## 5. Invariants affected

PROJECT.md invariant 6 becomes: runners reach the internet and DNS, nothing
else on the host or its networks, except `network.allow` entries, the
registry cache port **and the DNS forwarder port (53/udp+tcp on the bridge
IP)**.

## 6. Security notes

- The forwarder answers only sources in the runner subnet and listens only on
  the bridge IP.
- **The runner config is chosen by source IP.** A job is root inside its own
  network namespace and can change its address. Because upstreams and the
  cache are host-wide (§9 Q5), a faked IP only changes the AAAA policy and the
  metrics labels of the job's *own* queries. Every runner resolves every
  name the same way, so nothing leaks between runner configs. Runner configs
  that need different resolvers (e.g. a client's private DNS) use `use: host`
  with their own Docker DNS, or wait for a follow-up with real client
  identity.
- No query logging by default (debug level only).

## 7. Implementation order (each step runnable)

1. Spike (§8), with results in `docs/spikes/dns-forwarder-2026-11/`.
2. `internal/dnsfwd` core with fake upstreams: drops, delays, SERVFAIL,
   truncation, A-lost/AAAA-answered races.
3. `gha-scaleset dns` service, control socket, unit, `install-dns.sh` /
   `install.sh`, netfw UDP host ports.
4. Daemon wiring (spec DNS, `GHA_RUNNER_DNS` + entrypoint, client
   registration/sync, probe, `-check`), metrics segment.
5. Config, schema, examples (`99-advanced`, a new `14-dns.yaml`), README,
   PROJECT.md; live check; release.

## 8. Spike: verify before building

- Docker embedded DNS with `--dns A,B`:
  - Does it fail over on unreachable (REJECT), on timeout, on SERVFAIL, on
    REFUSED?
  - Is the order fixed?
  - What is its per-server timeout?
- The runner's dockerd with `daemon.json` `dns`: which DNS do these get?
  - `container:` job, `services:`, `docker run`
  - classic build and BuildKit
  - buildx `docker-container` builder
  - compose (default network)
- Is the runner's IP known and registered before the first DNS query? Count
  `unknown_clients` over 50 runner starts.
- HTTPS/SVCB `ipv6hint` use by curl, Go and Node in the runner image.
- Reproduce Marius's failure: N parallel resolvers against `192.0.2.99`
  from 4 runners. Measure the rate of IPv6-only answers and of 5 s stalls
  (`pass`, today), then repeat through the forwarder with `onlyIfNoA`.

## 9. Open questions (recommended default first)

1. **`dns.enabled` default.** **Decided: true.**
2. **`runner.dns.fallback` default.** **Decided: true.**
3. **`runner.dns.aaaa` default.** **Decided: `onlyIfNoA`.**
4. **GHA-015 first?** **Decided: no.** Ship with the port-53 drift check
   (§4.5); GHA-015 stays a separate ticket.
5. **Runner config by source IP.** **Decided: upstreams, timeouts and the
   cache are host-wide** (`dns.*`). Per runner config only `use`, `fallback`,
   `aaaa`. The source IP only selects the AAAA policy and metrics labels.
6. **Built-in forwarder.** **Decided: Go** (`x/net/dns/dnsmessage`).
7. **A single host upstream.** **Decided: warn only**; no public resolvers
   are ever added automatically.
8. **IPv6 egress for runners.** **Decided: separate ticket**,
   [GHA-019](GHA-019-runner-ipv6-egress.md). When it lands, `aaaa:
   onlyIfNoA` stays the default; a runner config with IPv6 egress may set
   `pass`.

## Acceptance criteria

- [x] Spike (§8) recorded; design adjusted where it disagrees
      ([results](../../docs/spikes/dns-forwarder-2026-11/results-bbb-invoices-2026-11-11.md)).
- [x] Forwarder: cache (positive/negative, TTL clamps, LRU bound), coalescing,
      retry/failover, TCP fallback, serve-stale, AAAA policies incl.
      `ipv6hint`; unit tests, including "A lost, AAAA answered" → no IPv6-only
      answer under `onlyIfNoA`/`strip` (`TestALostAAAAAnsweredGivesNoIPv6OnlyAnswer`).
- [x] Host-wide `dns.*` (upstreams, timeout, attempts, cache) and per runner
      config `runner.dns.{use,fallback,aaaa}` (root + aux), schema,
      flags/env, `-print-config`, capability-gated default on unsupported
      platforms (`use: auto` → host on macOS).
- [x] Firewall drift check for the port-53 rules: WARN on change,
      `gha_scaleset_dns_firewall_ok`; test with a chain rewritten by a
      config without `dns.enabled` (`TestMissing`, `TestFirewallCheckLoop`).
      Note: off in the unprivileged daemon (can't read iptables);
      `gha_scaleset_dns_silent_clients` covers it there.
- [x] Runners and everything their jobs start use the forwarder by default;
      `use: host` restores today's behaviour; a job's own resolv.conf / `--dns`
      bypasses it (live check: runner, `docker run`, user network, `--dns`).
- [x] Separate unprivileged service; firewall 53/udp+tcp on the bridge IP only;
      `-check` probe; fallback works with the service stopped (live check: 21 ms).
- [x] Metrics segment `dns` with GHA-017 profile labels.
- [x] README, examples (`14-dns-forwarder.yaml`, `99-advanced.yaml`, `11-macos.yaml`),
      PROJECT.md invariants 6 and 13; `make gate` green (dnsfwd 90%, total 85.8%).
- [x] Live on bbb-invoices: the failure reproduced directly (9..24 IPv6-only,
      22..39 failed per 3 000 lookups), gone through the forwarder (0 / 0);
      upstream queries for 12 000 lookups: 41; p95 4 s → ~210 ms.

## Validation

`make gate`; `docs/spikes/dns-forwarder-2026-11/` scripts and results
(bbb-invoices); workflow checks for each container path in §8.

## Completion
- Commit/PR: gha-scaleset 0.14.0 (7830dac forwarder, d5ab4c0 multi-socket UDP,
  and the deploy fixes commit after it); runner image bbb-gha-runner:0.7.0.
- Date: 2026-11-11
- Notes: deployed on bbb-invoices (gha-dns + gha-scaleset 0.14.0, config backup
  `config.yaml.bak-pre-0.14.0`, previous binary `/usr/local/bin/gha-scaleset.0.11.2`).
  Found during the deploy (fixed, see results): single UDP socket overflowed
  under bursts; Docker masquerades host->bridge-IP traffic, so the daemon's
  probe comes from the host's public address (forwarder answers the host for
  the probe name only); drift check needs root. Follow-ups: none new
  (GHA-015 still owns the shared-chain problem; GHA-019 IPv6 egress).
