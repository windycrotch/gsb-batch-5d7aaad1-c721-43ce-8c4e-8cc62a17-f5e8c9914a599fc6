---
id: GHA-014
title: Runner network shaping - per-runner min/max throughput (tc HTB + ifb)
state: TODO
owner: ""
priority: low
depends: [GHA-011]
created: 2026-11-11
found-in: split out of GHA-011 (independent, needs CAP_NET_ADMIN and a spike)
---

# GHA-014 — Runner network shaping

## Context

GHA-011 gives runners `min` (admission + kernel floors) and `max` (limits)
for CPU, memory, disk and disk I/O. Network has neither: one runner can fill
the uplink (image pulls, artifact uploads) and slow every other runner and
the prod services on the host.

## Design (from GHA-011, unchanged)

```yaml
host:
  capacity: {netMbps: 1000}          # auto: link speed of the default route's interface
runner:
  resources:
    min: {netMbps: 200}              # HTB rate; booked in the GHA-011 ledger
    max: {netMbps: 1000}             # HTB ceil
```

- Egress (runner -> world): HTB on the host side of the runner's veth (the
  runner's download direction) and the runner's upload via an `ifb`
  redirect of the veth's ingress. Root class on the bridge =
  `allocatable.netMbps`.
- Classes per runner created at start, removed with the runner; leftovers
  cleaned at startup (by veth name / class id derived from the container).
- Needs `CAP_NET_ADMIN` in the dropped daemon when any `netMbps` is set
  (added to the kept capabilities only then).
- `netMbps` joins the GHA-011 ledger (admission) like the other resources.

## Acceptance criteria

- [ ] Spike: tc/ifb with Sysbox veths, under the unprivileged daemon;
      accuracy and CPU cost of shaping at 1-10 Gbit/s.
- [ ] Config, schema, flags/env, examples, README.
- [ ] HTB rate/ceil per runner, both directions; booked in admission.
- [ ] Live measurement (iperf3 through the cache-free path) on bbb-invoices.

## Completion
- Commit/PR:
- Date:
- Notes:
