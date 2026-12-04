---
id: GHA-019
title: Runner IPv6 egress - let jobs reach IPv6 destinations, firewalled like IPv4
state: TODO
owner: ""
priority: low
depends: [GHA-009, GHA-018]
created: 2026-11-11
found-in: GHA-018 §9 Q8 - CI jobs may legitimately need IPv6-addressed resources
---

# GHA-019 — Runner IPv6 egress

## Context

- The runner network is IPv4-only by design. `netfw` refuses to start if
  IPv6 is enabled on it, because every rule is IPv4 (`iptables`) and an IPv6
  path would bypass the firewall (GHA-009, PROJECT.md invariant 6).
- So a job can't reach an IPv6-only destination, whatever DNS returns.
  GHA-018 hides AAAA answers for names that also have IPv4 (`aaaa:
  onlyIfNoA`), but IPv6-only names still resolve and then fail with
  ENETUNREACH.

## Goal

Optional IPv6 egress for runners, with the same guarantees as IPv4: only the
internet and DNS, no host, no private/special ranges, rejected (not dropped),
applied gap-free, `-check`-able.

## Scope / design (to refine)

- Root config: `network.ipv6: false` (default) | `true`. Only with a usable
  global IPv6 route on the host (detected, else refuse to start).
- Docker network with IPv6 (`--ipv6`, a ULA /64 subnet, NAT66 through Docker's
  `ip6tables`), or a routed prefix when the host has one.
- `ip6tables` chains mirroring `GHA-CI` / `GHA-CI-IN`: block ULA `fc00::/7`,
  link-local `fe80::/10`, loopback, multicast, documentation and mapped
  ranges, the host's own addresses; allow DNS upstreams over IPv6 if any;
  `network.allow` accepts IPv6 entries.
- GHA-018 forwarder: may use IPv6 upstreams; per runner config `aaaa` may be
  `pass` when IPv6 egress is on.
- Per-runner metrics: network counters unchanged (per interface).

## Acceptance criteria

- [ ] Spike: Docker IPv6 + Sysbox runner + nested dockerd on bbb-invoices
      (does Hoster B give the VPS a routed /64? NAT66 vs routed).
- [ ] Firewall parity tests (IPv4 rule set ⇔ IPv6 rule set), gap-free apply, `-check`.
- [ ] Config, schema, flags/env, examples, README, PROJECT.md invariant 6.
- [ ] Live check: IPv6-only host reachable from a job; host and ULA ranges rejected.

## Completion
- Commit/PR:
- Date:
- Notes:
