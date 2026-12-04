# Runner startup: where a job's wait goes (bbb-invoices, 2026-11-07)

**Question** (a colleague's report, on another server and network, before
the registry cache existed): "the runner takes ~4 min to start; it keeps
trying to connect to a local registry".

**Method.** Real GitHub jobs from
[`.github/workflows/tools-gha-scaleset-bench.yaml`](../../../../../.github/workflows/tools-gha-scaleset-bench.yaml),
triggered by pushing `bench/gha-scaleset-*` branches: one `single` job, then a
`burst` of 8 at `maxRunners: 4`, `runs-on: bbb-ci`. gha-scaleset 0.6.3
timestamps every step on the critical path (daemon side + `/run/gha-phases`
written by the runner image) and logs one `runner prep` line per job; the
raw lines are in [`prep-lines.txt`](prep-lines.txt). Host: 16 vCPU KVM,
Sysbox 0.7.1, runner image 0.6.3 (actions-runner 2.338.1).

## Results (seconds, handoff to the scale set → first step)

**Single job, cold runner** (3 runs; the colleague's case)

| phase | who | median | min | max |
|---|---|---|---|---|
| `dispatch` | GitHub → daemon | 0.08 | 0.06 | 0.09 |
| `register` | **gha-scaleset** (JIT at GitHub) | 0.49 | 0.34 | 0.75 |
| `prepare` | **gha-scaleset** | 0.00 | 0.00 | 0.02 |
| `container` | Docker + Sysbox | 2.23 | 1.70 | 3.70 |
| `boot` + `config` | runner image | 0.24 | 0.20 | 0.49 |
| `dockerd` | runner image (private dockerd) | 4.15 | 3.74 | 4.28 |
| `runner_start` | runner image | 0.35 | 0.22 | 0.50 |
| `runner_session` | Actions runner + GitHub | 3.19 | 3.15 | 3.67 |
| `job_fetch` | Actions runner + GitHub | 4.66 | 3.51 | 5.28 |
| `volumes` | gha-scaleset | 0.01 | 0.00 | 0.01 |
| **total** | | **15.59** | 14.63 | 16.53 |

**Burst of 8 at `maxRunners: 4`, cold runners** (20 jobs): total median
18.2 s (11.5-25.9). Same per-phase picture; `dispatch` grows to a 5.2 s
median (max 16 s) because jobs 5-8 wait for a free slot, and `dockerd` and
`container` stretch up to 12 s / 8 s when four runners boot at once.

**Runner already up when the job came** (4 jobs, `minRunners`-style warm
runner): total median 10.4 s, all of it `runner_session` + `job_fetch`
(GitHub assigning the job and the runner downloading it).

## What is gha-scaleset's

- Its own work, `register` + `prepare`: **median 0.46 s, max 1.12 s**. That
  is one GitHub API call (JIT registration) plus local bookkeeping.
- `container` (2.2 s) is `docker run` under Sysbox. Measured separately on
  the same host: Sysbox 2.96 s avg vs plain runc 1.22 s avg; that ~1.7 s is
  the price of the isolation (own user namespace, no `--privileged`).
- `dockerd` (~4 s) is the job's private Docker daemon, which is what makes
  `docker`/`compose`/`buildx` safe inside jobs.
- `runner_session` + `job_fetch` (~8 s) is the GitHub Actions runner itself
  talking to GitHub; every self-hosted runner pays it, ephemeral or not.

## The "4 minutes, retrying a local registry"

Reproduced. Before 0.6.3 the runner firewall **dropped** blocked traffic.
A connection to a blocked address then hangs until the TCP connect timeout,
~2 min each (measured: 134 s to the host's port 5000, 135 s to 172.17.0.1).
Docker tries a configured mirror before falling back, per image, so a
runner whose mirror is unreachable waits minutes per pull: measured
**185 s for one `docker pull busybox`** with a legacy `registryMirror` on an
unreachable private address. That is what a config copied from a host with
a different runner subnet produces (mirror/cache IP not on that host's
bridge).

Fixed in 0.6.3:

1. The firewall **rejects** instead of dropping (TCP reset, ICMP
   admin-prohibited): same protection, but a blocked connection fails at
   once. Same pull with the mirror rejected: **2 s** (from 185 s).
2. Startup and `-check` refuse a `registryCache.listen` that isn't the
   runner network's bridge IP and a `runner.registryMirror` on a private
   address runners can't reach, with a message naming the right IP.
3. The firewall opens a legacy `registryMirror` port on the bridge IP again
   (dropped in 0.5.0).
4. dockerd readiness is polled every 0.2 s instead of 1 s.

## Not measured here

GitHub-hosted runners for comparison: the workflow has a `hosted` job on
`ubuntu-latest`, but its queue/start times are only visible in GitHub's UI
or API (no token for that here). Compare with the run's job timings there.
