# runbox

Single-use, sandboxed CI runners on one host: GitHub Actions **runner scale
sets** backed by plain Docker + **Sysbox**. No Kubernetes. Apache-2.0
([LICENSE](LICENSE)).

Built by [Big Bad Byte](https://bigbadbyte.com/open-source/runbox?utm_source=github&utm_medium=referral&utm_campaign=runbox-2026q4&utm_content=readme-builtby).

Formerly gha-scaleset; see [Upgrading to 1.0.0](#upgrading-to-100) for the renamed binary, units, paths, env and metrics.

Trusted jobs that Sysbox can't run (e.g. bubblewrap) can use the `runc` or `host`
runtime on their own scale set ([Runtimes](#runtimes-runnerruntime)).

- A small Go daemon (`runbox`) uses GitHub's
  [`actions/scaleset`](https://github.com/actions/scaleset) client (v0.5.0) to register
  scale sets, long-poll for jobs and start runners on demand. One daemon can serve
  several GitHub orgs/repos/clients ("profiles"), within server-wide limits.
- **One container per job.** Each runner gets a just-in-time (single-use) registration,
  runs exactly one job, exits, and its container is deleted.
- Each runner container runs under `sysbox-runc` (default) with **its own `dockerd`**: no
  `--privileged`, no host `docker.sock`, root inside maps to an unprivileged host uid.
  `docker build`, `buildx`, `compose`, service containers all work inside the job.
- Runners sit on their own bridge (`runbox`) with a firewall the daemon sets up
  itself: internet + DNS only; the host, other Docker networks, Tailscale and
  private ranges are blocked (exceptions: `network.allow`).
- **Runner DNS forwarder** (`runbox-dns`, on by default): a caching, retrying
  resolver on the runner bridge; no half answers, no IPv6-only answers on the
  IPv4-only runner network.
- Optional **registry cache** (`runbox-registry-cache`): one host-wide cache of
  public **and private** images for all runners, access still decided by the
  registry per runner; on a size-capped disk image.
- The daemon starts as root for setup, then runs as an **unprivileged user**
  with only the capabilities it needs (with `runtime: host` its root parent
  stays to start and stop host runners for it, nothing else). Per-runner and total CPU/memory/disk/IO
  limits; Prometheus metrics down to per-job resource use.

```
GitHub ──long-poll──> runbox (systemd, host)
                         │  JIT config per job
                         ▼
     docker run --runtime=sysbox-runc --cpus 4 --memory 10g --network runbox
       └─ runbox-gha-runner: tini → entrypoint → private dockerd → run.sh (1 job) → exit
```

## Quick start

```bash
# on a Linux host with Docker + Sysbox (sysbox-runc registered), from a release tarball:
sudo ./deploy/install.sh                       # binary, unit, user runbox, runner image
sudo install -m 0600 app.pem /etc/runbox/app.pem
sudoedit /etc/runbox/config.yaml         # start from examples/01-minimal.yaml
sudo runbox -config /etc/runbox/config.yaml -print-config   # what it will do
sudo ./deploy/install-dns.sh /etc/runbox/config.yaml && sudo systemctl enable --now runbox-dns   # runner DNS forwarder
sudo systemctl enable --now runbox       # creates network + firewall, then runs unprivileged
sudo runbox -config /etc/runbox/config.yaml -check          # docker, firewall, GitHub
# optional registry cache: examples/12-registry-cache.yaml, then
sudo ./deploy/install-registry-cache.sh /etc/runbox/config.yaml
sudo systemctl enable --now runbox-registry-cache-storage runbox-registry-cache && sudo systemctl restart runbox
```

Workflows: `runs-on: [self-hosted, linux, x64]` (the defaults) or the scale set name.

**Contents:** [Behaviour](#behaviour) ·
[Configuration](#configuration) · [Examples](#examples) ·
[Profiles](#profiles-one-server-several-github-orgsreposclients) ·
[Privileges, network and limits](#privileges-network-and-limits-rfc-gha-009) ·
[Volumes](#volumes) · [Registry cache](#registry-cache-caching-public-and-private-images) ·
[Runner DNS](#runner-dns-forwarder-rfc-gha-018) ·
[Metrics](#metrics) · [Runner image](#the-runner-image) ·
[GitHub auth](#github-authentication) · [Operations](#operations) ·
[Upgrading](#upgrading) · [Deploy](#deploy) ·
[Security model](#security-model-what-this-does-and-doesnt-protect) ·
[CI drivers](#ci-drivers) · [Platforms](#platforms) · [CI/CD](#cicd-and-versioning) ·
[Layout](#layout)

## Layout

Contributing: [PROJECT.md](PROJECT.md) (invariants, package rings,
`make gate`), with [AGENTS.md](AGENTS.md) and
[DEVELOPMENT.md](DEVELOPMENT.md); tickets in [rfc/](rfc/README.md).

| Path | What |
|---|---|
| `cmd/runbox` | daemon: CLI, one goroutine per profile running its CI pool with independent backoff; config reload (`reload*.go`, `supervisor.go`: profiles started, stopped, updated live; `parentwatch.go`, `docsource.go`: the config source and the `user:` parent side; rfc GHA-029) |
| `internal/configuration` | configuration package (rfc CFG-001; [notes](docs/configuration-lib/README.md)): layered, reloadable configuration, change notification, file and git sources (own git v2 client over HTTPS/SSH) |
| `internal/ci` | CI-driver contract: `Driver`, `Pool`, neutral `Event`/`Job`/`Registration`, registry |
| `internal/driver/github` | GitHub Actions driver: scale sets, JIT registrations, message sessions, label sync |
| `cmd/labelprobe`, `cmd/volprobe` | diagnostics: GitHub label handling; live volume checks (modes, per-job attach, unsafe socket) on a host |
| `internal/metrics` | Prometheus `/metrics`, `/healthz`, `/readyz` |
| `internal/config` | option table (single source for defaults, flags, env, schema, help), profiles, validation, reload classes (`reload.go`), effective config tree (`tree.go`) |
| `internal/scaler` | CI-agnostic scaling: accept jobs, keep `min(max, min+assigned)` runners, global budget, timeouts, per-job volumes |
| `internal/runtime` | Docker API (owner-labelled containers), runner network, repo-volume slots + ID-mapped mounts |
| `internal/testutil` | fakes shared by tests (runtime, mounter); never imported by production code |
| `cmd/sizecaps`, `cmd/covergate` | CI gates: size caps and coverage floor (see [PROJECT.md](PROJECT.md)) |
| `internal/dnsfwd` | runner DNS forwarder: cache, coalescing, upstream retry/failover/TCP, serve-stale, AAAA policies, UDP+TCP server, control socket |
| `internal/regcache` | registry cache: per-runner tokens, upstream access check, content store, exact cap, eviction, stale-on-error, control socket |
| `cmd/docker-credential-gha` | in the runner image: `watch` relays the job's `docker login`s (plain Docker config) to the registry cache; the credential helper protocol stays for old configs |
| `internal/netfw` | runner firewall: detection (subnet, bridge, DNS) + rules, `network.allow`, gap-free apply, check |
| `internal/privdrop` | root setup then re-exec as `user:` with exact capabilities |
| `internal/diskimg` | disk images on loop devices (syscalls, direct I/O; file systems registered: ext4, btrfs): registry cache, `runner.resources.max.diskMB`, a cloned volume's managed image |
| `internal/slices` | systemd slices for `limits.*` (all runners, per profile) |
| `internal/resources` | per-runner cgroup v2 / netns / disk readings for metrics |
| `config.schema.json` | JSON Schema of the config file (generated; CI fails if stale) |
| `examples/` | config examples, each validated by the tests |
| `image/` | runner image: official `actions-runner` + private dockerd entrypoint + job-started hook |
| `deploy/` | `install.sh`, `install-registry-cache.sh`, systemd units (`runbox`, `runbox-registry-cache`, `runbox-registry-cache-storage`), `migrate-0.6.0.sh`; legacy: `setup-network.sh`, `registry-cache-storage.sh`, `registry-mirror/` |
| `docs/` | spikes and benchmarks with scripts and raw results (evidence behind the RFCs) |

## Behaviour

- **Scaling:** target = `min(maxRunners, minRunners + TotalAssignedJobs)`. Scale-down is
  natural (runners exit after their job); runners that never get a job are recycled after
  `runner.timeouts.idle` and deregistered from GitHub.
- **Timeouts** (`runner.timeouts`, every runtime, ceilings per profile): `start`
  replaces a runner whose image hasn't started its runner process in time (stuck
  pull, dockerd, registration; GitHub hands the job to the replacement), `job`
  removes a runner whose job runs too long (GitHub fails the job), `idle` (above),
  `lifetime` hard-kills runaway runners, `stop` bounds one removal attempt,
  `admission` warns about runners waiting long for room. `start` and `job` are
  off by default.
- **Daemon restart / upgrade:** idle runners older than 2 min are removed, **busy runners
  keep running** and are re-adopted on start (their job is not killed); younger idle ones
  are kept too, because GitHub may already have assigned them a job that hasn't been
  reported yet. Each runner's repo/workflow/job is remembered across restarts
  (`/var/lib/runbox`). `-kill-busy-on-exit` removes everything on stop.
- **Config change:** applied while running (see
  [Config reload](#config-reload-and-config-from-git-rfc-gha-029)): running
  runners keep their image and limits; a change that needs root restarts the
  daemon as above; a profile's restart keeps its runners.
- **GitHub session drops** (network, GitHub outage, rate limit): only the session is
  reconnected, with backoff. Runners, their capacity slots and housekeeping stay as they
  are; busy jobs keep running and keep exactly one slot. While the session is down no new
  runners are started (they couldn't be registered); timeouts and cleanup continue.
- **Blocked destinations fail fast:** the runner firewall *rejects* (TCP reset / ICMP),
  it never silently drops, so a job or the runner's dockerd that tries a blocked
  address (a wrong mirror, a registry on another subnet, the host) gets an error at
  once instead of hanging ~2 minutes per connection attempt. `-check` and startup
  also refuse an explicit `registryCache.listen` / `dns.listen` that is not the
  runner network's gateway IP (the default `auto` always is) and a
  `runner.registryMirror` on an unreachable private address (typical when a
  config is copied to a host with another runner subnet).
- **Docker restart:** the host has `live-restore: true`, so runner containers survive a
  dockerd restart too.
- **Failed container removal** (e.g. dockerd briefly unavailable): the runner stays
  tracked as *pending removal* and keeps its capacity slot and volume mounts, so no
  replacement can push the host above `maxRunners`. Removal is retried every 10s,
  doubling up to 5 min; capacity, volume slots and the GitHub registration are released
  only after Docker confirms the container is gone. Pending removals survive a daemon
  restart (found again by label).
- **Crash safety:** leftovers are found by label `io.github.bigbadbyte.runbox.owner=<profile>/<scale set>`;
  exited ones are removed on start, as are stale repo-volume slots. Removal re-checks the
  label first, so a bad ID can never remove an unrelated container. If a container fails
  to start, its JIT registration is removed so no "offline" runner lingers in GitHub.
- The scale set is **reused** across restarts (queued jobs are kept). GitHub ignores label
  edits on existing scale sets, so when the configured labels change the daemon recreates
  the scale set (only while it has no runners) and reads the stored labels back.
  `runbox -profile <p> -delete-scaleset` removes one from GitHub.

## Configuration

One YAML file (`-config`), and/or flags, and/or environment variables. Every key
has all three forms: `runner.resources.max.memoryMB` is
`--runner.resources.max.memoryMB 8192` and
`RUNBOX_RUNNER_RESOURCES_MAX_MEMORYMB=8192`. Precedence: defaults < file < env < flags.
(Before 1.0.0: `GHA_SCALESET_*`; still read through 1.x with a warning, the
`RUNBOX_` name wins if both are set.)

- Schema: [`config.schema.json`](config.schema.json) (also `runbox -print-schema`).
  Editors pick it up via the `# yaml-language-server: $schema=...` line in the examples.
- Effective config per profile: `runbox -config x.yaml -print-config`.
- Everything, including the profile rules below: `runbox -h`.
- Old names (`gateway:` etc., before 0.6.0) are still accepted with a
  warning; see [Upgrading](#upgrading).

Default labels are `[self-hosted, linux, x64]` plus the scale set name, so classic
`runs-on: self-hosted` jobs land here.

### Config reload and config from git (rfc GHA-029)

The config is re-read every `config.interval` (default 5m) and on SIGHUP
(`systemctl reload runbox`), and a change applies **without a
restart** where it can. Each option's class is in `-h` (`{reload: ...}`) and
the schema:

| Class | Examples | What happens |
|---|---|---|
| live | `minRunners`, `runner.timeouts.*`, `runner.image`, `runner.imageAuth.*`, `runner.resources.max.*` (not `diskMB`), `runner.sandbox.*`, `logLevel`, root `maxRunners` | the next decision or the next runner uses it; **running runners keep theirs** (a running job's image or limits never change). A new `runner.image` is pulled and checked first; if that fails, the profile keeps its previous runner settings (ERROR logged) |
| profile | `maxRunners` (per profile), `url`, `name`, `labels`, `app.*`, `token`, `runner.runtime`, `runner.namePrefix`, `runner.registries`, `runner.resources.max.diskMB` | only that profile's CI session and scaler restart; its runners keep running and are re-adopted. Profiles added under `aux:` start; profiles removed (`aux: {name: ~}` or deleted) stop taking jobs, busy runners finish, then their scale set is deleted. |
| restart | `user`, `network.*`, `limits.*`, `runner.resources.min.*`, `volumes.*`, `registryCache.*`, `dns.*`, `metrics.*`, `logFormat`, `runner.sandbox.host.*`, and any change that needs a new firewall port, new capabilities or the privilege helper (e.g. a profile's `runner.registryMirror`, the first `runtime: host` profile) | needs root (firewall, slices, privilege helper) or another service: a **graceful restart** (exit 75, systemd restarts it); busy runners keep running and are adopted |

A change that doesn't resolve (e.g. `minRunners` > `maxRunners`) is not
applied: the running config stays, one ERROR is logged and
`runbox_config_reloads_total{result="invalid"}` counts it. Every
applied change logs the per-key diff (secrets masked).

**Config from git** (bootstrap with only the binary and env): the
`config.*` options are command line / env only, never in a config file.

```sh
RUNBOX_CONFIG_SRC_SECRET=github_pat_... \
runbox -config /etc/runbox/config.yaml \
  --config.src.type git --config.src.url https://github.com/bigbadbyte/infra \
  --config.src.ref main --config.src.path hosts/bbb-invoices/runbox.yaml
```

- The document is fetched at start and on every reload (own git client:
  HTTPS with a token, or SSH with a key and `--config.src.knownHosts`; no
  git binary needed), written atomically to `-config` (0600, plus
  `-config.src` with source, commit and time), and used from there. If the
  repository is unreachable at start, the last copy is used (WARN); without
  one, the start fails.
- **Secrets never in the repository**: the fetched file references host
  files (`app.privateKeyFile`, `runner.imageAuth.passwordFile`) or the
  secrets come from env (`RUNBOX_APP_PRIVATEKEY`,
  `RUNBOX_RUNNER_IMAGEAUTH_PASSWORD`, `RUNBOX_CONFIG_SRC_SECRET`;
  per profile `RUNBOX_AUX_<P>_...`).
- **`config.src.origins`**: regular expressions (anchored, matched on the
  normalized URL) of where the source may be; default exactly
  `config.src.url`. The secret is only ever sent there.
- With `user:` the root parent fetches (it holds the source secret) and
  hands the daemon each new document; the daemon never sees the source.
- Whoever can push to that file controls the runners (within the root's
  `runner.allowedRuntimes`), like root on the host: protect the branch.
- Unit file: [`deploy/runbox.service`](deploy/runbox.service)
  (`ExecReload` sends SIGHUP); for git, add the options in a drop-in
  (example in [`examples/18-config-from-git.sh`](examples/18-config-from-git.sh)).

## Examples

Every file in [`examples/`](examples) is validated against the schema and the
loader by the tests; `99-advanced.yaml` must set every option (also enforced).

| File | Shows |
|---|---|
| [`01-minimal.yaml`](examples/01-minimal.yaml) | org-level scale set with a GitHub App, all defaults |
| [`02-dedicated-label-only.yaml`](examples/02-dedicated-label-only.yaml) | opt-in only: jobs must name the scale set |
| [`03-warm-pool-big-runners.yaml`](examples/03-warm-pool-big-runners.yaml) | fewer, bigger runners, one kept warm |
| [`04-volumes-and-registry-cache.yaml`](examples/04-volumes-and-registry-cache.yaml) | persistent shared / per-repo / per-workflow volumes + registry cache |
| [`05-restricted-runner-group.yaml`](examples/05-restricted-runner-group.yaml) | limit which repositories can use the runners |
| [`06-repo-level-pat.yaml`](examples/06-repo-level-pat.yaml) | one repository with a PAT instead of an App |
| [`07-flags-and-env-only.sh`](examples/07-flags-and-env-only.sh) | no config file: flags and env |
| [`08-multi-client.yaml`](examples/08-multi-client.yaml) | several GitHub orgs on one server within server-wide limits |
| [`09-clients-only-root-as-template.yaml`](examples/09-clients-only-root-as-template.yaml) | clients only; the root is just limits + defaults |
| [`10-extra-volumes.yaml`](examples/10-extra-volumes.yaml) | arbitrary host mounts, modes, the (unsafe) host Docker socket |
| [`11-macos.yaml`](examples/11-macos.yaml) | macOS host driving a Linux VM's Docker |
| [`12-registry-cache.yaml`](examples/12-registry-cache.yaml) | registry cache for public + private images, disk cap, outages, metrics |
| [`14-dns-forwarder.yaml`](examples/14-dns-forwarder.yaml) | runner DNS forwarder: upstreams, IPv6 policy, a client keeping Docker's DNS |
| [`13-heavy-and-normal-on-one-host.yaml`](examples/13-heavy-and-normal-on-one-host.yaml) | rare heavy and everyday jobs on one server: min/max, admission, priority, capacity advertising |
| [`15-trusted-nested-runner.yaml`](examples/15-trusted-nested-runner.yaml) | Sysbox for everything plus a trusted `runc` scale set for bubblewrap-style jobs (`runner.allowedRuntimes`) |
| [`16-host-runtime.yaml`](examples/16-host-runtime.yaml) | trusted jobs as sandboxed processes on the host (`runtime: host`) |
| [`17-private-runner-image.yaml`](examples/17-private-runner-image.yaml) | the runner image in a private registry (`runner.imageAuth`) |
| [`18-config-from-git.sh`](examples/18-config-from-git.sh) | config from a git repository, reloaded in-process; secrets in env; systemd drop-in |
| [`99-advanced.yaml`](examples/99-advanced.yaml) | every option with reasoning: limits, unprivileged `user:`, a trusted `runc` profile, `network.allow`, per-runner disk/IO, registry cache, a full and a minimal client |

## Profiles: one server, several GitHub orgs/repos/clients

The root of the config is the `default` profile (active only when it has a `url`).
`aux.<name>` adds a profile: its own scale set, listener and GitHub credentials,
overriding the root for that profile only (`--aux.gloss.app.installationID 2`,
`RUNBOX_AUX_GLOSS_APP_INSTALLATIONID=2`). Each profile runs and retries
independently: one client's revoked App does not affect the others.

Root values are limits, not just defaults:

| Rule | Options |
|---|---|
| **Global**: root only | `logLevel`, `logFormat`, `metrics.*`, `runner.runtime`, `runner.network`, `user`, `network.allow`, `registryCache.*`, `host.*` |
| **Ceiling**: a profile may only lower it | `maxRunners`, `runner.resources.max.*` (cpus, memoryMB, pids, diskMB, io*; 0 = unlimited, so under a capped root a profile can't set 0), `runner.timeouts.*` (except `admission`; 0 for `start`/`job` = off, so under a set root a profile can't set 0), `limits.cpus`, `limits.memoryMB` |
| **Floor**: a profile may only raise it | `minRunners` |
| **Free**: inherited, freely overridable | `driver`, `url`, `name`, `labels`, `runnerGroup`, `app.*`, `token`, `runner.image`, `runner.registries`, `runner.registryMirror`, `runner.resources.min.*` (up to the profile's own max), `runner.resources.advertise`, `runner.timeouts.admission`, `runner.priority`, `runner.namePrefix` (never inherited), `volumes.*` |

- Root `maxRunners` is also the server-wide total: all profiles together never run
  more (extra jobs wait queued in GitHub). The sum of profiles' `minRunners` must fit in it.
- Checked at startup: no two profiles register the same scale set; no shared
  `volumes.shared.hostPath` across different GitHub owners; runner name prefixes
  don't overlap (`runner.namePrefix` is never inherited, default `rbx-<profile>-`).
- Every runner container carries `io.github.bigbadbyte.runbox.owner=<profile>/<scale set>`;
  a profile only ever lists, adopts or removes its own containers.

## Volumes

`volumes` is a map of named mounts. Every volume has the same fields:

| Field | Meaning |
|---|---|
| `hostPath` | host path; empty disables the volume |
| `mountPath` | path inside the runner |
| `mode` | `r`/`w`/`x` letters or one octal digit: `rwx`/`7`, `rx`/`5`, `r`/`4`. No `w` = read-only, no `x` = noexec. Read is required. |
| `flags` | extra mount flags: `ro`, `noexec`, `nosuid`, `nodev` (restricting, always allowed); `suid`, `dev` (lift the `nosuid,nodev` default of managed and cloned volumes; need `unsafe: true`) |
| `unsafe` | extra volumes only: required for host paths that break isolation and for the loosening flags |
| `source` | where the data comes from. Unset: the directory `hostPath`. `clone`: a per-runner copy-on-write clone, see [Cloned volumes](#cloned-volumes-eg-a-pre-warmed-varlibdocker) |
| `maxSize` | cloned volumes only: each runner's limit, base + own growth |

**Predefined, managed volumes** (directories owned by uid/gid 1001, the in-container
`runner` user; Sysbox ID-maps them; default mode `rwx`; always `nosuid,nodev`):

| | `shared` | `repo` | `workflow` |
|---|---|---|---|
| Host | `hostPath` | `hostPath/<owner>/<repo>/` | `hostPath/<owner>/<repo>/<workflow>/` |
| In runner | `/mnt/shared`, `$RUNNER_SHARED_DIR` | `/mnt/repo`, `$RUNNER_REPO_DIR` | `/mnt/workflow`, `$RUNNER_WORKFLOW_DIR` |
| Visible to | every job of the profile, all repos | jobs of that repository | jobs of that workflow file in that repository (all runs, branches, matrix legs) |
| Mounted | at container start | when the job starts | when the job starts |

**Extra volumes**: any other name. With `hostPath`, the host path (directory,
file, socket or device) is bind-mounted as-is at container start, default mode
`rx`; with `source.clone`, the runner gets its own clone instead (default mode
`rwx`, `nosuid,nodev`). They are not
managed: no per-repo split, no ownership changes, so files keep their host
uid/gid. Host paths that give runners access to the host (docker/containerd
sockets, `/`, `/proc`, `/sys`, `/dev`, `/etc`, `/root`, `/home`,
`/var/lib/docker`, ...) are refused unless the volume sets `unsafe: true`; the
daemon logs a warning for each unsafe volume at startup. Mounting the host Docker
socket in particular gives every job root on the server and bypasses Sysbox; see
[`examples/10-extra-volumes.yaml`](examples/10-extra-volumes.yaml).

How `mode` and `flags` are enforced: `ro` via the bind mount; `noexec` (and `nosuid,nodev` for
managed and cloned volumes) via a host-side staging mount under `/run/runbox/stage`
that the container then binds. Inside the Sysbox container these flags are
locked: root in the job can neither remount them nor re-bind the path without
them (verified with `cmd/volprobe`). For `repo`/`workflow` the flags are set on
the ID-mapped mount when it is attached.

Profiles inherit every volume from the root and can override single fields
(`aux.gloss.volumes.repo.mode: rx` keeps the inherited `hostPath`), disable one
(`hostPath: ""`) or add their own. CLI: `--volumes.<name>.<field>`,
`--aux.<p>.volumes.<name>.<field>`; env: `RUNBOX_VOLUMES_<NAME>_<FIELD>`,
`RUNBOX_AUX_<P>_VOLUMES_<NAME>_<FIELD>` (`_` in a name stands for `-`).

Notes on `workflow`: `<workflow>` is the workflow file name without
`.yml`/`.yaml`, from the job's `jobWorkflowRef`. The key always uses the job's
**own** repository, so a reusable workflow called from several repos gets one
directory per calling repo. It is for separation of concerns and avoiding
collisions between workflows of one repo, not a security boundary.

How per-job volumes (repo, workflow) are attached: the job is only known once
GitHub assigns it, after the runner container is up. Each runner starts with an
empty slot per volume (`hostPath/.slots/<runner>`, bound with `rslave`
propagation); on `JobStarted` the daemon mounts the job's directory onto it,
ID-mapped into the container's user namespace. The image's
`ACTIONS_RUNNER_HOOK_JOB_STARTED` hook waits (up to 60 s) for all of them before
the first step and **fails the job** rather than letting it run without them.
Slots are removed with the runner; the data stays. Owner/repo/workflow names are
validated, so a job can't name a path outside `hostPath`.

**Early attach** (0.22.0, rfc GHA-038). GitHub delivers `JobStarted` on the
scale set's next long-poll, so a job used to wait ~45 s (one poll cycle) for its
volumes. Now the hook first reports the job's identity: a per-agent script
(`/usr/local/lib/runbox-agent/job-identity`; for the actions runner
`GITHUB_REPOSITORY GITHUB_RUN_ID`, which a workflow cannot override) writes
`job_claim <time> <owner/repo> <run id>` to `/run/runbox-phases`. The daemon checks
runners every 0.5 s while a job GitHub gave this scale set is waiting. A claim
counts only if it matches such a job, not yet started (same owner/repo and run
id); the attach uses that job's identity from GitHub, not the claim's text. The
**repo** volume is attached at once; the **workflow** volume too when every
waiting job of that run in this scale set has the same workflow (a claim names
the run, not the job: a run that also calls a reusable workflow waits for
`JobStarted` for it). `JobStarted` then confirms: another repository or workflow,
or no `JobStarted` within 2 min, kills the runner (the job fails). Without the
script (older images) or without a match, nothing changes. Scaling, job
acceptance and assignment are unchanged; one runner still runs exactly one job.
Metric: `runbox_volume_early_attach_total{result}`.

**In container jobs and nested containers** (`container:`, `services:`,
`docker run`, compose): volumes are mounted into the runner container only.
Nested containers run on the runner's private dockerd, so a workflow passes
them on with the runner-side path:

```yaml
jobs:
  build:
    runs-on: bbb-ci
    container:
      image: node:22
      volumes: [/mnt/repo:/mnt/repo, /mnt/shared:/mnt/shared]
    services:
      db: {image: postgres:16, volumes: ['/mnt/workflow/pg:/var/lib/postgresql/data']}
    steps:
      - run: docker run --rm -v /mnt/repo:/cache alpine ls /cache   # plain docker run / compose: same
```

Measured on `bbb-ci` (2026-11-09,
[workflow](.github/workflows/probe-containers.yaml),
[results](docs/spikes/container-jobs-2026-11/results-bbb-invoices-2026-11-09.txt)):

| | plain job | `container:` job / nested container |
|---|---|---|
| `/mnt/shared`, `/mnt/repo`, `/mnt/workflow` | mounted | only if listed in `volumes:` / `-v`; then the same data (also the per-job `repo`/`workflow` dirs) |
| `$RUNNER_SHARED_DIR` & co. | set | **unset**: use the paths `/mnt/...` |
| write | as uid 1001 | as root: yes (files then belong to root on the host); as another uid: **no** (dirs are 0750 uid 1001), run as 1001 or `--user 1001` |
| mount flags (`ro`, `noexec`, `nosuid,nodev`) | enforced | inherited by the nested mount; root in the nested container (even `--privileged`) can't remount them |
| registry cache | yes | yes: pulls are done by the runner's dockerd (a `docker:` CLI image in a container job gets the runner's socket) |
| `docker login` inside the container job | relayed to the cache | *not measured*: the container job has its own `~/.docker/config.json` without the runner's credential helper (it was empty in the test), so a login there most likely stays there and private images then pull uncached; logging in from a plain job keeps the cache in the loop |

Things to know:

1. **Concurrent jobs share them.** Two jobs of the same workflow (matrix legs,
   overlapping runs), the same repo, or of any repo (shared, extra volumes) can
   write the same file at once. Use per-key subdirectories and atomic writes
   (`write tmp && mv`) or `flock`.
2. **They are the only state that crosses jobs**, so a writable volume lets a job
   poison what later jobs read. The repo and workflow volumes limit that to one
   repository; `shared` and writable extra volumes do not. Prefer `mode: r`/`rx`
   where jobs only need to read, and runner groups to keep untrusted repos away.
3. **Root in a job writes them as the owner.** Keep managed volumes on dedicated
   directories; the config refuses system paths for them and requires them not to
   nest in each other.
4. **Not for Docker images.** Each runner's `dockerd` keeps images in its own
   container storage, deleted with the runner. Use the
   [registry cache](#registry-cache-caching-public-and-private-images) for pulls,
   a [cloned volume](#cloned-volumes-eg-a-pre-warmed-varlibdocker) at `/var/lib/docker` to
   start runners with images already extracted, and BuildKit caches for layers,
   e.g. `--cache-to type=local,dest=$RUNNER_REPO_DIR/bk,mode=max`.
5. **No size limit or eviction.** Add a timer such as
   `find /srv/runbox -xdev -path '*/.slots' -prune -o -type f -atime +14 -print -delete`,
   or put them on their own filesystem.
6. **Not an artifact store.** Use `actions/upload-artifact` / `download-artifact`
   to pass data between jobs of one run.

### Cloned volumes (e.g. a pre-warmed `/var/lib/docker`)

rfc GHA-032. Even with a warm registry cache, every runner's own `dockerd`
pulls, decompresses and writes each image again. A burst of N jobs does that N
times. A **cloned volume** gives each runner instead a **writable copy-on-write
clone of a shared base**: the clone takes ~0.1 s and no disk until the job
writes. Selected finished jobs **refresh** the base, so it follows what jobs
actually use; there is no image list to maintain.

A cloned volume is an ordinary volume with `source.clone`: any name, any
`mountPath`, any number per runner. Nothing in runbox knows what it
holds. Mounted at `/var/lib/docker` it is the runner's Docker state (images
and build cache already there); at `/opt/hostedtoolcache` a tool cache.

Measured on bbb-invoices (6 runners at once pulling `node:22`, `python:3.12`,
`golang:1.25`, ~4.3 GB, through the registry cache): **45 s** with clones of a
warm base, **659 s** with empty `/var/lib/docker` dirs
([results](docs/spikes/cloned-volumes-2026-11/results-bbb-invoices-2026-11-19.md)).

```yaml
volumes:
  dockerdata:                      # any name
    mountPath: /var/lib/docker     # this path makes it Docker's state
    maxSize: 80GiB                 # per runner: base + its own growth; empty = unlimited
    source:
      clone:
        backend: btrfs             # or zfs
        uri: /srv/runbox/docker       # where the base lives, see "Filesystem" below
        image: {size: 200GiB, preallocate: true}   # no spare disk: the daemon mounts a btrfs image at uri
        maxSize: 50GiB             # a base never exceeds this; empty = unlimited
        refresh:
          interval: 10m            # new data visible no sooner than this
          when:                    # rules ORed, fields ANDed, anchored patterns
            - repo: 'org/app'
              workflows: ['build\.ya?ml']
              events: [push]
              refs: ['refs/heads/main']
              protectedRef: true   # needs App permissions Actions + Contents: Read
              result: success      # or succeeded, failure/failed, cancelled/canceled, skipped
          prepare:                 # applied in order before a clone may become the base
            - {type: files, delete: ['containers/.*', 'volumes/[0-9a-f]{64}']}
            - {type: owner, uid: 1001, gid: 1001}   # no root-owned leftovers (see below)
  toolcache:                       # a second cloned volume on the same runners
    mountPath: /opt/hostedtoolcache
    source: {clone: {uri: /srv/runbox/tools, refresh: {when: [{repo: 'org/app', result: success}]}}}
```

Every field, with comments: [`examples/19-cloned-docker-volume.yaml`](examples/19-cloned-docker-volume.yaml).

How it works, in `uri`:

| Slot | What |
|---|---|
| `active` | read-only base every new runner clones (absent at first: runners start empty, as without the volume) |
| `latest` | read-only, staged by a refresh; replaces `active` no sooner than `interval` |
| `previous` | the active base before the last swap; `-volume-rollback <volume> -profile <p>` makes it active again |
| `clones/<runner>` | the runner's writable clone, deleted with the runner |

1. **Refresh.** When a runner's job completes and matches a `when` rule, its
   clone (container gone, so nothing writes to it) is copied, the `prepare`
   steps run on the copy, and it becomes `latest`. Jobs that don't match (fork
   PRs included) still *use* the base, but never change it. Rules use facts
   from GitHub, never from the job: `repo`, `workflows` (workflow file name),
   `events` and `result` come with the job; `refs` and `protectedRef` are read
   from the GitHub REST API when the job ends (see
   [permissions](#cloned-volume-github-permissions)). A rule with
   `refs`/`protectedRef` never matches a fork or pull-request run, and a failed
   lookup never promotes (`runbox_volume_refresh_total{result="skipped",
   reason="ref_lookup"}`, logged with the missing permission). To let pull
   requests refresh the base, set `fork: false` with `events: [pull_request]`:
   only pull requests from branches of the same repository match, never from
   forks (a fork PR runs as the base repo, so only the run's head repository
   tells them apart; read from the API like `refs`, and an unknown head
   repository counts as a fork). `result`
   accepts `success`, `failure`, `cancelled`, `skipped` and their aliases
   (`succeeded`, `failed`, `canceled`, ...); GitHub's spelling is matched the
   same way.
2. **Nothing content-specific is pruned.** Images and build cache are what a
   Docker base is for; use `prepare` deletes for leftovers (stopped
   containers, named volumes) and the size limits to bound growth.
   Prepare step types (applied in order to the copy, never to the runner's
   clone): `files` deletes paths matching `delete`; `owner` chowns everything
   (or what matches `paths`) to `uid`:`gid`, without following symlinks. A
   `container:` job runs as root, so a work-dir base taken from one is
   root-owned: the next non-container job (the runner user, uid 1001) then
   gets a checkout git calls "dubious ownership", or files it cannot
   rewrite. Add `{type: owner, uid: 1001, gid: 1001}` to such volumes.
3. **Size limits.** `source.clone.maxSize`: a prepared clone above it is not
   promoted (logged, `reason="too_large"`); the current base stays.
   `maxSize`: each runner's limit, base + its own growth; a job sees "disk
   quota exceeded" beyond it. The two backends count it slightly differently
   when a job *deletes* base data:

   | | What counts | Job deletes 30G of a 40G base, then writes 60G, maxSize 80G |
   |---|---|---|
   | btrfs (simple quotas) | what the runner wrote: at most `maxSize - base` | refused after 40G |
   | zfs (`refquota`) | what the runner sees | allowed (10 + 60 = 70G) |

   btrfs could count like zfs (full qgroups), but on bbb-invoices that made
   other runners' writes stall for up to 7 s for over 3 minutes after a
   batch of clones was deleted, so btrfs keeps simple quotas. The difference
   is always the safe one: btrfs refuses earlier, never later.
4. **Free space.** The daemon watches every file system the volume can fill:
   the pool's and, for a sparse managed image, also the host file system
   holding the image file. Levels per file system, all counted on top of the
   slack (`source.clone.space`, each a size or a percentage of that file
   system):

   | Level | Default | Below it |
   |---|---|---|
   | `slack` | 1 GiB | never used: room to log in and repair a full host |
   | `reserve` | min(5 GiB, 20%) | no clone is made and nothing is promoted; profiles mounting the volume start no runner, their jobs stay queued (`runbox_queue_length{reason="space"}`); others keep running. Resumes once free is back above 1.5 x the reserve |
   | `warn` | 20% | alarm only (log line, `runbox_volume_fs_below{level="warn"}`) |

   Measured live: the gate closed at the reserve, refused the next clone,
   skipped the promotion and reopened once space came back above the resume
   level ([results](docs/spikes/cloned-volumes-2026-11/results-bbb-invoices-2026-11-20-space.md)).
   Runners already running keep writing (each up to its `maxSize`), so with a
   sparse image set `image.preallocate: true` where you can: then the image can
   never grow into the host disk.
5. **Mount flags.** Like every managed volume, a clone is mounted `nosuid,nodev`;
   `mode` and `flags` work as for other volumes (`flags: [noexec]`; `suid`,
   `dev` need `unsafe: true`). Nested Docker works with all of them, `noexec`
   included: overlayfs mounts the image layers afresh, so the flags don't reach
   nested containers (setuid `sudo` and `ping` in them work; measured live).
6. **`uri` must be on the backend's filesystem:** your own disk, or an image
   the daemon creates (`image.size`); see
   [Filesystem for the cloned volume](#filesystem-for-the-cloned-volume).
   `-check` and startup refuse anything else. A volume mounted where
   `runner.resources.max.diskMB` puts its directories (`/var/lib/docker`,
   `/home/runner/_work`) collides with it and is refused; runtime `host` can't
   mount cloned volumes.
7. **Per-workflow bases** need a scale set per heavy workflow (routed by
   `runs-on`), because a GitHub job is bound to a runner only after the runner
   started. Volumes and profiles with the same `uri` share one base.

#### Filesystem for the cloned volume

Copy-on-write clones need a filesystem that can make them (btrfs or zfs); most
hosts' root filesystem is ext4 or xfs. Three ways to get one at `uri`:

| | When | Setup |
|---|---|---|
| **Managed image** (`image.size`) | no spare disk (the usual case) | Nothing but `btrfs-progs`. At start, as root, the daemon creates the sparse file `image.file` (default `<uri>.img`), formats it btrfs and loop-mounts it at `uri` with direct I/O and `discard=async`. Raising `image.size` grows it **on config reload** (`systemctl reload runbox`, or the next `config.interval`), in the running daemon, with runners kept; shrinking is refused and logged. Changing `image.file` or `preallocate`, or adding an image, restarts the daemon gracefully (root phase). btrfs only. |
| **Own btrfs** (no `image`) | a spare disk or partition | `mkfs.btrfs /dev/sdX && mount /dev/sdX /srv/runbox/docker` (+ fstab). The daemon enables quotas and hands `uri` to `user:`. |
| **Own zfs** (`backend: zfs`, no `image`) | a zfs pool exists | `zfs create -o mountpoint=/srv/runbox/docker tank/runbox-docker` and delegate: `zfs allow -u runbox create,clone,destroy,snapshot,mount,promote,rename,send,receive,hold,readonly,mountpoint,canmount,refquota tank/runbox-docker` |

Without `image`, runbox creates no filesystem: `-check` and startup
refuse a `uri` that isn't on the backend's filesystem, and the message says how
to fix it.

**What a managed image costs.** A loop device turns a file into a block device,
so every write passes through two filesystems: btrfs inside the image, then the
host's ext4 holding the file (block allocation, journal, and with a sparse file
also growing it). The registry cache's `storage.cap: hard` works the same way
with an ext4 image (`/srv/runbox/registry-cache.img`). Both now use **direct I/O**
on the loop device: without it, data is cached twice (inside the image and
again as the host's cached image file) and flushed twice. Measured on
bbb-invoices (2026-11-20, QEMU disk, 3 GB, three runs each,
[results](docs/spikes/cloned-volumes-2026-11/results-bbb-invoices-2026-11-19.md)):

| Big writes, ordinary (buffered) writer + fsync | MB/s |
|---|---|
| native ext4 | 319–330 |
| ext4 in an image, direct-I/O loop | 273–310 |
| ext4 in an image, buffered loop (before) | 52–233 |

A writer that already uses O_DIRECT saw no reliable difference (~200–300
MB/s either way).

Extracting the `node:22` file tree (27k files) plus `sync` was within noise of
native either way (13–20 s). For a cloned volume the gap matters less than the
numbers suggest: the point of the base is that runners write little, and the
6-runner burst above (45 s vs 659 s) ran on such an image. `discard=async`
returns the space of deleted clones to the host; without it the sparse file
would only ever grow. The kernel silently stays buffered where the host
filesystem can't do direct I/O; the start log says `directIO=false` then.
A spare disk is still faster where you have one.

The zfs backend differs from btrfs in one way you will see: a new base is a full
copy (`zfs send | receive`, ~30 s for a 1.6 GB base), because a zfs clone
depends on what it was cloned from. Clones of the base are still instant
(~0.4 s). A replaced base that runners still use is kept under the name
`retired-*` (unmounted) and destroyed when its last runner ends.

#### Cloned volume: GitHub permissions

| Rule field | Where it comes from | GitHub App permission | PAT |
|---|---|---|---|
| `repo`, `workflows`, `events`, `result` | the scale-set job messages | none beyond *Self-hosted runners* | none extra |
| `refs` | `GET /repos/{o}/{r}/actions/runs/{run}` | **Repository → Actions: Read** | classic: `repo`; fine-grained: *Actions: Read* |
| `protectedRef` | the run above + `GET /repos/{o}/{r}/branches/{branch}` | **Repository → Actions: Read** and **Contents: Read** | classic: `repo`; fine-grained: *Actions: Read*, *Contents: Read* |
| `fork` | the run above (`head_repository`) | **Repository → Actions: Read** | classic: `repo`; fine-grained: *Actions: Read* |

The App must be installed on (or have access to) the repositories the rules
name. On start, every rule with `refs`/`protectedRef` and a literal `repo` is
checked against the API: a missing permission fails the start and names it
(`read workflow runs of org/app (App permission Actions: Read): ... (needs
actions=read)`). Rules with a repo pattern can't be checked up front; a
missing permission then shows up as `reason="ref_lookup"` skips. Costs one or
two API calls per finished job whose other rule fields matched (installation
token limit: 5000/h).

Metrics (label `volume` on all of them): `runbox_volume_refresh_total{result,reason}`,
`runbox_volume_clone_seconds`, and in segment `clonevol`:
`runbox_volume_base_bytes{slot}`, `_base_age_seconds`,
`_size_limit_bytes` (the volume's `maxSize`), `_clone_size_limit_bytes`
(`source.clone.maxSize`), `_clone_bytes{runner,kind}`, and per file system
(`layer` = `pool` or `host`): `_fs_used_bytes`, `_fs_free_bytes`,
`_fs_level_bytes{level}` (warn, reserve, slack), `_fs_below{level}` (1 while
below warn / reserve). Alert on `runbox_volume_fs_below{level="warn"} == 1`.
See [`examples/19-cloned-docker-volume.yaml`](examples/19-cloned-docker-volume.yaml).

## Metrics

`/metrics` has segments, selectable with `?segments=` (default: all):
`core` (runners, jobs), `go` (Go runtime, process), `registry_cache`
(fetched over its control socket on each scrape;
`runbox_registry_cache_up 0` when it doesn't answer), `runners`
(per-runner resources, below), `per_run` (only with `metrics.perRun.enabled`,
below). Prometheus: `params: {segments: [core,registry_cache]}` in the
scrape config. With `metrics.legacyNames` (default true through 1.x) every
family is also served under its name before 1.0.0 (`gha_scaleset_*`).

**Job wait / runner prep** (segment `core`): where the time goes between
GitHub handing a job to the scale set and its first step. The phases are
sequential and add up to the total:

| `phase` | Who | What |
|---|---|---|
| `queue` | GitHub | queued → handed to the scale set (GitHub currently leaves this timestamp empty) |
| `dispatch` | GitHub → daemon | message delivery to the daemon, incl. waiting for a free slot at `maxRunners` |
| `register` | runbox | JIT registration at GitHub (one API call) |
| `prepare` | runbox | volume slots, disk image, registry cache token |
| `container` | runbox + Docker | `docker create` + start under Sysbox |
| `boot`, `config` | runner image | entrypoint up; iptables backend, `daemon.json`, registry config |
| `dockerd` | runner image | the runner's private dockerd until ready |
| `runner_start` | runner image | dockerd ready → runner process launched |
| `runner_session` | runner + GitHub | runner login, broker session, GitHub assigning it the job |
| `job_fetch` | runner + GitHub | job download until the job-started hook runs |
| `volumes` | runbox | waiting for per-job volumes |

`runbox_runner_prep_phase_seconds{phase}` (histogram per phase),
`runbox_runner_prep_seconds` (total), and one log line per job:
`runner prep runner=... job=... phases="dispatch=0.08s register=0.75s ... total=16.53s"`.
A runner that was already up when the job came (`minRunners`) skips
`register`..`runner_start`. Measured on bbb-invoices (2026-11-07, 18 jobs,
[results](docs/bench/runner-startup-2026-11/results.md)): **~15-17 s** from
handoff to first step for a cold runner, of which runbox's own work
(`register` + `prepare`) is **~0.5 s**; the rest is Docker/Sysbox, the
runner's dockerd and GitHub's runner session.

**Per-runner resources** (segment `runners`, Linux/cgroup v2), labelled
`profile, scale_set, driver, runner, repo, workflow, job`:

| Series | Meaning |
|---|---|
| `runbox_runner_cpu_seconds_total{mode="user\|system"}`, `..._cpu_throttled_seconds_total`, `..._cpu_limit_cores` | CPU from the runner's cgroup |
| `runbox_runner_pressure_seconds_total{resource="cpu\|memory\|io",kind="some\|full"}` | time stalled waiting for a resource (the per-container stand-in for idle/iowait, which only exist host-wide) |
| `runbox_runner_memory_bytes{type="anon\|file\|kernel\|sock\|shmem"}`, `..._memory_peak_bytes`, `..._memory_limit_bytes`, `..._oom_kills_total` | memory (`anon` is the RSS-like part; per-process RSS/VSZ are not tracked) |
| `runbox_runner_io_bytes_total{device,op}`, `..._io_ops_total{device,op}` | block I/O |
| `runbox_runner_network_{bytes,packets,errors}_total{direction="rx\|tx"}` | network (all interfaces but lo) |
| `runbox_runner_disk_used_bytes{mount="/\|/var/lib/docker"}` | writable layer and the runner's own Docker data, every 60 s |
| `runbox_runner_job_info{workflow_run_id,event,job_id,job_mode}` | 1 for the running job (absent while the runner is idle). `workflow_run_id` is the number in `/actions/runs/<id>`, `event` what triggered the run (`push`, `pull_request`, …), `job_id` GitHub's job id (`run_id`: same value, deprecated, removed in a later release) |

Runner series disappear with the runner. For history, every finished job
adds to `runbox_job_{cpu_seconds,memory_peak_bytes,io_bytes,network_bytes,disk_used_bytes}`
histograms (labels `profile, scale_set, driver, repo, workflow, job, job_mode`), e.g.
the p95 peak memory of a workflow:
`histogram_quantile(0.95, sum by (le) (rate(runbox_job_memory_peak_bytes_bucket{workflow="ci.yml"}[7d])))`.

**Containers inside a job** (rfc
[GHA-012](rfc/archive/GHA-012-nested-container-metrics.md)): the runner
totals above include everything the job starts. The breakdown per container
is `runbox_runner_container_{cpu_seconds_total,memory_bytes,memory_peak_bytes,io_bytes_total,pressure_seconds_total}`
with the runner labels plus `container`, `image`, `role`, `service`, and per
job `runbox_job_container_{cpu_seconds,memory_peak_bytes}{…,job_mode,role,image}`
(recorded when the runner is removed, including containers that ended
earlier; sampled every 5 s).

| `role` | Container |
|---|---|
| `job` | the workflow's `container:` |
| `service` | a `services:` entry (`service` = its key, e.g. `db`) |
| `action` | `uses: docker://…` and Docker container actions |
| `step` | anything a step starts: `docker run`, compose, buildx, … |

`job_mode` (on every job series and histogram, and on `runbox_runner_job_info`)
is `container` when the job ran in a `container:` image, `host` when its steps
ran on the runner itself. Filter with it, e.g. CPU of plain jobs only:
`sum by (workflow) (rate(runbox_job_cpu_seconds_sum{job_mode="host"}[1d]))`,
or which services use the most memory:
`topk(5, max by (image) (runbox_job_container_memory_peak_bytes_sum{role="service"} / runbox_job_container_memory_peak_bytes_count{role="service"}))`.
Network stays per runner (nested containers share its interface). Live check
on bbb-invoices:
[results](docs/spikes/nested-metrics-2026-11/results-bbb-invoices-2026-11-10.txt).

**Per workflow run** (rfc
[GHA-013](rfc/archive/GHA-013-per-run-metrics.md)). Live runner series
join to their run through `job_info`, e.g. CPU per run right now:
`sum by (workflow_run_id) (rate(runbox_runner_cpu_seconds_total[1m]) * on (runner) group_left (workflow_run_id) runbox_runner_job_info)`.

The job histograms above merge all runs of a workflow. To keep per-run
numbers after the runners are gone, enable `metrics.perRun` (root only, off
by default):

```yaml
metrics:
  perRun:
    enabled: true
    ttl: 24h        # a job's per-run series stay exported this long after it ended
    maxRuns: 2000   # safety cap on runs kept; oldest dropped first (logged)
```

This adds `runbox_run_job_*` next to every `runbox_job_*` family
(`cpu_seconds, memory_peak_bytes, io_bytes, network_bytes, disk_used_bytes`,
and `run_job_container_{cpu_seconds,memory_peak_bytes}`): same buckets, same
labels plus `workflow_run_id` and `event`. `runbox_job_*` stay as they
are. E.g. the 5 runs of `ci.yml` from today's merges:
`sum by (workflow_run_id) (runbox_run_job_cpu_seconds_sum{workflow="ci.yml",event="push"})`,
and summing the run label away gives the same totals as `runbox_job_*`.

Cost, measured (`go test ./internal/metrics -run PerRunCost -v`): **~85
series per job** (~340 for a 4-job run), about 2 KiB of daemon memory and
18 KiB of `/metrics` per job. Kept series = jobs finished within `ttl`; e.g.
200 jobs/day with `ttl: 24h` is ~17k series and ~3.5 MiB more per scrape.
`ttl` and `maxRuns` bound the daemon and the scrape, **not Prometheus**: what
was scraped stays there for Prometheus' retention, and every run adds new
series (head memory, often 1–3 KiB per series). If that's too much, shorten
the retention or drop the family at scrape time:

```yaml
metric_relabel_configs:
  - source_labels: [__name__]
    regex: runbox_run_job_.*
    action: drop
```

They are served in their own segment, so a separate (slower) scrape job
can take them, or a scrape can leave them out: `/metrics?segments=per_run`
vs. `?segments=core,go,runners` (plus `registry_cache` if used).

`metrics.runLabels` and `metrics.perRun` build on the per-runner metrics, so
they need Linux with cgroup v2 like those (elsewhere the daemon logs a warning
and ignores them); `metrics.exemplars` and `metrics.nativeHistograms` work on
every platform.

**Run labels on runner series** (`metrics.runLabels: true`, default off):
`workflow_run_id`, `job_id`, `event` go on every `runbox_runner_*`
and `runbox_runner_container_*` series, so you can filter directly:
`runbox_runner_memory_bytes{workflow_run_id="21667643306",type="anon"}`.
That adds no series in the daemon (a runner runs one job), but it changes the
label set of all runner series (recording rules, dashboards matching exact
label sets) and an idle runner's series restart when it picks up its job
(the idle part keeps the labels empty).

**Exemplars** (`metrics.exemplars`, default **on**): every observation of the
label-free histograms (`runbox_job_*`, `job_container_*`,
`job_duration_seconds`, `job_queue_seconds`, `runner_startup_seconds`,
`runner_prep_seconds`, `runner_prep_phase_seconds`) carries one sample
`{workflow_run_id, runner, event}`, so a heatmap dot leads to the run behind
it, without any extra series. Exemplars exist only in the OpenMetrics format;
`/metrics` serves it when the scraper asks (Prometheus does), else plain text
as before. Prometheus keeps them with `--enable-feature=exemplar-storage`; in
Grafana enable "Exemplars" on the query and add a data link to
`https://github.com/<org>/<repo>/actions/runs/${__value.raw}` on
`workflow_run_id`. Note: OpenMetrics writes `le="16.0"` where the text format
has `le="16"`, and Prometheus stores what it gets (measured: Prometheus
3.16 keeps `le="16.0"`; VictoriaMetrics, which scrapes text, keeps `le="16"`).
Switching to 0.10 therefore starts new `_bucket` series in Prometheus once;
`histogram_quantile` and `sum by (le)` don't care, queries pinned to an exact
`le` value do. `metrics.exemplars: false` restores the plain text format
exactly.

**Native histograms** (`metrics.nativeHistograms`, default off): every
histogram above (and `run_job_*`) also carries a native form: one series
per label set with sparse ~9%-wide buckets, queried as
`histogram_quantile(0.95, sum(rate(runbox_job_memory_peak_bytes[1d])))`,
`histogram_count(...)`, `histogram_sum(...)`, `histogram_fraction(0, 2e9, ...)`.
The native form only travels in the protobuf exposition, requested only by
native-aware scrapers: Prometheus 3.8+ with `scrape_native_histograms: true`
in the scrape config (the `native-histograms` feature flag is a no-op
there; 2.40–3.7 use `--enable-feature=native-histograms`); add
`always_scrape_classic_histograms: true` to keep `_bucket` too. Text
scrapers (VictoriaMetrics/vmagent, Vector, curl) see exactly the classic
series. For
`run_job_*` this is what cuts the cost in a native-aware TSDB: 1 series per
label set instead of ~13. Grafana 10+ draws them in heatmaps.

**Scrape config.** Our series have their own `job` label (the workflow job),
which clashes with Prometheus' target label `job`: without `honor_labels: true`
Prometheus renames ours to `exported_job` (VictoriaMetrics/vmagent too).
Tested on bbb-invoices with Prometheus 3.16, VictoriaMetrics 1.156 and
Vector 0.61 ([results](docs/spikes/per-run-metrics-2026-11/results-bbb-invoices-2026-11-10.txt)):

```yaml
scrape_configs:
  - job_name: runbox
    honor_labels: true                      # keep our job="<workflow job>"
    scrape_native_histograms: true          # only with metrics.nativeHistograms
    always_scrape_classic_histograms: true  #   ... and keep _bucket as well
    static_configs: [{targets: ["127.0.0.1:9464"]}]
# exemplars: prometheus --enable-feature=exemplar-storage
```

**Job summary log line**: on removal of a runner that ran a job the daemon
logs `job summary run=… event=… repo=… workflow=… job=… runner=… job_mode=…
cpu_s=… mem_peak=… io_read=… io_write=… net_rx=… net_tx=… disk=… image=…
imageVersion=…` (bytes), regardless of the metrics settings, e.g.
`journalctl -u runbox | grep 'job summary' | grep run=21667643306`.

**Which build ran what** (0.21.1): the daemon's first log line is
`runbox starting version=… defaultRunnerImage=…`; every `runner
started` line has `image`, `imageVersion`, `imageRevision` and `imageID` (what
the container was actually started from, read from Docker), and so has every
`job summary`. Inside a runner, the image's version is in
`/etc/gha-runner-version` and `$RUNBOX_RUNNER_VERSION`, and its entrypoint logs
`[runbox-entrypoint] gha-runner <version> (<revision>)` first. Images built
before 0.21.1 show the OCI label of a release (`org.opencontainers.image.version`)
or nothing. Find the jobs of one runner image:
`journalctl -u runbox | grep 'job summary' | grep imageVersion=0.21.0`.

Per-run observations are kept in `$STATE_DIRECTORY/per-run-metrics.json`
and re-exported after a restart. Jobs whose run id GitHub didn't send are
left out.

`metrics.listen` (root only, e.g. `127.0.0.1:9464`; empty disables) serves:

- `/metrics`: Prometheus text format
- `/healthz`: process alive
- `/readyz`: 200 once every profile passed preflight

Per-profile series carry `profile`, `scale_set` and `driver` labels (rfc
[GHA-017](rfc/archive/GHA-017-metrics-driver-label-root-profile.md)):

| Label | Value |
|---|---|
| `profile` | the runner config: `root` for the root of the config, else the `aux.<name>` |
| `scale_set` | the scale set name (`name`) |
| `driver` | the CI driver (`driver`, e.g. `github`) |
| `runner` | (runner series only) the runner container, e.g. `rbx-bbb-ci-1a2b3c4d` |

`root` is only the metrics name; config, `-profile`, logs and container
labels call the root profile `default`. Both names are reserved for `aux`.
E.g. busy runners per driver: `sum by (driver) (runbox_runners{state="busy"})`.

| Metric | Type | |
|---|---|---|
| `runbox_build_info{version}` | gauge | always 1 |
| `runbox_global_max_runners`, `runbox_global_runners` | gauge | server-wide cap (root `maxRunners`) and usage |
| `runbox_min_runners`, `runbox_max_runners` | gauge | configured bounds |
| `runbox_desired_runners` | gauge | `min(max, min + assigned jobs)` |
| `runbox_runners{state="idle\|busy"}` | gauge | runner containers |
| `runbox_listener_up` | gauge | 1 while the GitHub session is active |
| `runbox_runner_image_info{image,version}` | gauge | live runners per runner image (reference) and its version label, per profile (0.21.1). Two versions on one profile = runners from before and after a `runner.image` change |
| `runbox_runtime_info{runtime,confinement}` | gauge | 1 per profile: its runtime and `confinement` = `userns` (sysbox-runc), `container` (runc), `sandbox` (host); alert on anything but `userns` you didn't plan |
| `runbox_runners_started_total`, `runbox_runner_start_failures_total` | counter | |
| `runbox_runners_removed_total{reason}` | counter | confirmed removals: `job_completed`, `exited`, `timeout` (lifetime, idle), `start_timeout`, `job_timeout`, `shutdown`, `other` |
| `runbox_runner_remove_failures_total` | counter | failed removal attempts (retried) |
| `runbox_runners_pending_removal` | gauge | runners waiting for a retried removal (still hold a slot) |
| `runbox_queue_length{reason}` | gauge | jobs assigned to this profile with no runner yet, by why they wait: `slots` (maxRunners reached), `cpus`/`memory`/`disk`/`memAvailable` (the runner's min didn't fit, rfc GHA-011), `reserved` (room kept for a higher-priority profile), `space` (a cloned volume's storage is below its free-space reserve, rfc GHA-032); 0 for reasons that don't apply (rfc GHA-035) |
| `runbox_jobs_acquired_total`, `runbox_jobs_started_total` | counter | |
| `runbox_jobs_completed_total{result}` | counter | GitHub job result |
| `runbox_global_cap_deferrals_total` | counter | starts deferred by the server-wide cap |
| `runbox_volume_attach_total{kind,result}` | counter | repo/workflow attachments, `ok`/`error` |
| `runbox_volume_attach_seconds{kind,phase}` | histogram | per-job volume attach latency: `scheduled` (job started until the attach runs — event-loop queueing), `mount` (the mount syscalls) (rfc GHA-035) and `claimed` (the hook's claim until the volume is attached on it, rfc GHA-038) |
| `runbox_advertised_capacity` | gauge | jobs the profile tells GitHub it can take, sent on every poll (`runner.resources.advertise: admittable`, rfc GHA-041; absent otherwise) |
| `runbox_volume_early_attach_total{result}` | counter | volumes attached on the job's claim before `JobStarted` (rfc GHA-038): `attached`, `confirmed`, `mismatch` / `expired` (runner killed), `no_offer` (no job of this scale set matched: waited for `JobStarted`) |
| `runbox_profile_restarts_total` | counter | GitHub session reconnects after errors |
| `runbox_config_reloads_total{result}` | counter | config reloads (rfc GHA-029): `applied`, `unchanged`, `invalid` (doesn't resolve; running config kept), `error` (fetch failed; running config kept). Alert on `invalid`/`error` |
| `runbox_runner_startup_seconds` | histogram | container start until job start |
| `runbox_job_duration_seconds` | histogram | job start until completion |
| `runbox_job_queue_seconds` | histogram | queued until a runner was assigned (GitHub timestamps) |

Plus the standard `go_*` and `process_*` collectors. Useful alerts:
`runbox_listener_up == 0` for 5m, `increase(runbox_volume_attach_total{result="error"}[15m]) > 0`,
`runbox_global_runners >= runbox_global_max_runners` for 30m (saturation),
`runbox_runners_pending_removal > 0` for 10m (Docker can't remove containers).

## Runner DNS forwarder (rfc GHA-018)

Without it, every runner resolves through Docker's embedded DNS, which
forwards to the host's upstream servers with no cache and no retry. When an
upstream drops a query under load and the IPv4 (A) answer is the one lost,
the program gets only the IPv6 (AAAA) answer; the runner network is IPv4-only,
so the connect fails at once with `network is unreachable` (errno 101), a
misleading error for a DNS problem.

`runbox dns` (unit `runbox-dns`, unprivileged, only `CAP_NET_BIND_SERVICE`)
listens on the runner network's gateway IP, port 53 (udp+tcp; the daemon opens
it in the runner firewall). Per query it:

1. answers only the runner subnet (and registered runners);
2. serves from one LRU cache (TTLs clamped, NXDOMAIN/NODATA for the SOA
   minimum); identical in-flight lookups share one upstream query;
3. asks upstream with a per-attempt timeout, rotating across the servers;
   SERVFAIL, REFUSED and timeouts move on, truncated UDP answers are retried
   over TCP; never a partial answer;
4. if every upstream fails, answers from an entry expired less than
   `serveStale` ago (TTL 30 s), else SERVFAIL;
5. applies the runner config's `aaaa` policy.

| `runner.dns.aaaa` | AAAA (and HTTPS/SVCB `ipv6hint`) |
|---|---|
| `onlyIfNoA` (default) | only for names **without** an A record; if the A lookup fails: SERVFAIL, never IPv6 alone. IPv6-only names still resolve |
| `strip` | never |
| `pass` | unchanged (as before) |

Runners use it through Docker's own mechanisms: the runner container's DNS
(its embedded resolver forwards there) and `dns` in the runner's own
`daemon.json` (`RUNBOX_DNS`), so `container:` jobs, `services:`,
`docker run`, builds and compose inside the job use it too. Nothing
intercepts port 53: a job that writes its own `/etc/resolv.conf` or uses
`--dns 1.1.1.1` reaches that server directly.

```yaml
dns:                          # the forwarder: host-wide, root only
  enabled: true               # default
  listen: auto                # the runner network's gateway IP:53 (detected); auto:<port>, or an explicit ip:port
  upstreams: [host]           # host = systemd-resolved's uplinks, else /etc/resolv.conf (re-read on change); or IPv4[:port]
  timeout: 1s                 # per attempt
  attempts: 3                 # per query, across upstreams
  checkInterval: 2m           # firewall drift check
  cache: {maxEntries: 50000, minTTL: 0s, maxTTL: 1h, negativeTTL: 5m, serveStale: 1h}
runner:
  dns:                        # per runner config (root, aux.<name>)
    use: auto                 # auto (forwarder where enabled + supported) | forwarder | host (Docker's default, as before)
    fallback: true            # list the host's upstreams after the forwarder: a dead forwarder degrades to the old behaviour
    aaaa: onlyIfNoA
```

**Give it a second, independent upstream.** `upstreams: [host]` usually
means one provider's resolvers. When they fail for a zone, the forwarder has
nothing to fail over to. Seen on bbb-invoices on 2026-11-11: Hoster A's
resolvers answered SERVFAIL (`EDE 22 No Reachable Authority`) for every
`*.ubuntu.com` name while Canonical's IPv4 nameservers were unreachable, so
`apt-get update` in image builds failed. `upstreams: [host, 9.9.9.9]` fixed it
at once: the forwarder moves on after SERVFAIL. `runbox_dns_upstream_queries_total{result="servfail"}`
shows it happening.

Upstreams and the cache are the same for every runner config: the
forwarder knows runners by address, which a job (root in its own network
namespace) could fake, so nothing that decides what a name resolves to may
differ between runner configs. The address only selects the AAAA policy and
the metrics labels. On macOS (`11-macos.yaml`) `auto` means `host`.

**Where it listens (`listen: auto`, default; rfc GHA-020).** Only the
runner network's gateway IP is reachable for runners, and only the daemon
knows it (the forwarder has no Docker access). So the forwarder starts with
just its control socket; the daemon detects the runner network, opens the
port in the firewall and announces `<gateway IP>:53` (and the runner subnet)
on the control socket (`PUT /listen`); the forwarder binds there and
remembers it (`/var/lib/runbox-dns/listen.json`) for its next start. The daemon
re-announces every 30 s, so a restarted forwarder is bound again within 30 s,
and a moved runner network moves it. Until it is bound, runners use the
fallback. An explicit `ip:port` is bound at start and must be the gateway IP
(the daemon refuses to start otherwise: the firewall opens nothing else).
Where it is now: `curl -s --unix-socket /run/runbox-dns/control.sock http://d/listen`.

Install / upgrade: `sudo ./deploy/install-dns.sh /etc/runbox/config.yaml`
(user `runbox-dns`, unit, a copy of the config readable by it; re-run after
`dns.*` changes), `systemctl enable --now runbox-dns`, `systemctl restart
runbox` (opens the port, announces the address; new runners use it).
Start order doesn't matter. Rollback: `runner.dns.use: host`, restart
runbox.

**Firewall drift:** another runbox on the same runner network rewrites
the runner firewall from its own config ([GHA-015](rfc/backlog/GHA-015-shared-firewall-chain-ownership.md)).
Every `dns.checkInterval` the daemon checks that the forwarder's port is still
open; if not it logs a warning once and sets `runbox_dns_firewall_ok 0`
(runners then use the fallback). It does not re-add the rule. Reading the
firewall needs root: a daemon running as `user:` can't, so the check is off
there (one info line, the gauge stays absent) and
`runbox_dns_silent_clients` is the signal instead.

**Evidence so far is a synthetic test, not CI traffic**
([results](docs/spikes/dns-forwarder-2026-11/results-bbb-invoices-2026-11-11.md)):
a burst script resolving the same 20 hostnames from 4 containers at once
(3 000 lookups each, 128 in parallel, ~9 s) reproduced the reported
symptom directly (9..24 IPv6-only answers, 22..39 failures per container)
and showed none through the forwarder. The load was raised on purpose until
the failure appeared (a light run showed nothing), and repeating 20 names
inflates the cache hit rate, so the numbers say the symptom exists under
bursts and the forwarder removes it, not how often real jobs hit it. The
metrics below show the real picture over time.

**Metrics** (segment `dns`, from the forwarder's control socket on each
scrape; per runner config labels `profile, scale_set, driver`):

| Series | |
|---|---|
| `runbox_dns_up` | 1 if the forwarder answered the scrape |
| `runbox_dns_firewall_ok` (segment `core`) | 1 while the firewall opens the forwarder |
| `runbox_dns_queries_total{qtype,rcode}` | queries answered (`qtype`: A, AAAA, CNAME, HTTPS, MX, PTR, SRV, SVCB, TXT, other) |
| `runbox_dns_cache_hits_total`, `..._cache_misses_total` | per runner config |
| `runbox_dns_stale_served_total` | answered from expired entries (upstreams down) |
| `runbox_dns_aaaa_filtered_total` | answers the AAAA policy changed |
| `runbox_dns_upstream_queries_total{upstream,result}` | `ok, timeout, servfail, refused, truncated, error` |
| `runbox_dns_upstream_duration_seconds{upstream}` | histogram of successful attempts |
| `runbox_dns_cache_entries`, `runbox_dns_clients` | |
| `runbox_dns_silent_clients` | runners registered > 60 s that never asked: they can't reach it |
| `runbox_dns_unknown_clients_total`, `..._refused_sources_total`, `..._coalesced_total` | |
| `runbox_dns_query_duration_seconds{source}` | histogram, per runner config: what a runner waits for; `source`: cache, upstream, stale, error |
| `runbox_dns_listening{addr}` | 1 while bound (where), 0 while waiting for the daemon's announcement |
| `runbox_dns_start_time_seconds` | forwarder start (restarts reset its counters) |
| `runbox_dns_upstream_info{upstream}`, `..._upstream_changes_total` | upstream servers in use; set changes (cache flushed) |
| `runbox_dns_upstream_inflight` | upstream lookups in flight (after merging) |
| `runbox_dns_tcp_queries_total`, `..._truncated_total` | queries over TCP; UDP replies sent truncated |
| `runbox_dns_cache_capacity`, `..._cache_evictions_total` | cache bound; unexpired entries pushed out (raise `maxEntries` if it grows) |
| `runbox_dns_dropped_total{reason}` | no answer at all: `overload`, `malformed` |

Useful queries:

```promql
# share of lookups answered from cache
sum(rate(runbox_dns_cache_hits_total[1h])) / (sum(rate(runbox_dns_cache_hits_total[1h])) + sum(rate(runbox_dns_cache_misses_total[1h])))
# p95 lookup time per runner config, and per source
histogram_quantile(0.95, sum by (profile, le) (rate(runbox_dns_query_duration_seconds_bucket[1h])))
histogram_quantile(0.95, sum by (source, le) (rate(runbox_dns_query_duration_seconds_bucket[1h])))
# failing upstream attempts per server
sum by (upstream, result) (rate(runbox_dns_upstream_queries_total{result!="ok"}[1h]))
# queries answered SERVFAIL (nothing else could be done)
sum(rate(runbox_dns_queries_total{rcode="SERVFAIL"}[1h]))
```

Alerts: `runbox_dns_up == 0` for 5m, `runbox_dns_listening == 0`
for 5m, `runbox_dns_firewall_ok == 0`,
`runbox_dns_silent_clients > 0` for 5m,
`rate(runbox_dns_upstream_queries_total{result!="ok"}[5m]) > 0.1`,
`rate(runbox_dns_dropped_total[5m]) > 0`.

## Registry cache (caching public and private images)

Every runner starts with an empty Docker, so every job pulls every image again.
The registry cache (`runbox registry-cache`, its own service) caches images for
all runners, **including private ones**, without ever handing a private image
to a runner that couldn't pull it itself. Config walk-through:
[`examples/12-registry-cache.yaml`](examples/12-registry-cache.yaml). Design and
test evidence: [rfc GHA-006](rfc/archive/GHA-006-registry-caches.md),
[GHA-007](rfc/archive/GHA-007-gateway-outages-cap-metrics.md); latest
live checks: [private GHCR artifact](docs/spikes/registry-cache-image-2026-11/ghcrtest-results-bbb-invoices-2026-11-07.txt)
(A logged in: fetched; B logged in: served from cache, zero upstream bytes;
C without login: refused although cached),
[disk image](docs/spikes/registry-cache-image-2026-11/storagetest-results-bbb-invoices-2026-11-07.txt).

**How access works.** Each runner gets a random token. For every image a runner
asks for, the registry cache asks the upstream registry first, *as that runner*: with
the credentials the job logged in with (`docker login`, `docker/login-action`,
the runner's own login for `container:`/`services:`), or anonymously. Upstream's
answer (200/401/403/404) is the answer. Only after upstream said yes does the
runner get the cached layers of that image. A runner without credentials gets
exactly what anonymous access allows, even if the private image is fully cached.

**What jobs need to do: nothing**, except for buildx:

| Job does | Through the registry cache? |
|---|---|
| `docker pull/run`, `services:`, `container:`, `docker://` actions | yes, for every registry in `runner.registries` |
| `docker build` (default builder) | yes |
| `docker/setup-buildx-action` (docker-container builder) | only with `buildkitd-config: /etc/runbox/buildkitd.toml` |
| image names with a registry not in `runner.registries` | no, direct |

The registry comes from the image name: `busybox` is `docker.io`,
`quay.io/x/y` is `quay.io`. Each image only ever goes to its own registry
(directly, or through the registry cache); there is no fallback to *other*
registries.

**Private images**: log in as usual (`docker login`, `docker/login-action`).
Docker stores the login in its normal plain form (`auths` in
`~/.docker/config.json`; the runner image sets no credential helper, rfc
GHA-021), so every tool and every container that mounts that config can use
it. A small watcher in the runner (`docker-credential-runbox watch`) relays new,
changed and removed logins to the registry cache for this runner, within
about 0.2 s (a pull in that moment still works: it goes to the registry
directly). The watcher runs as root with the runner's `HOME`, because job
containers write their Docker configs as root, which the runner user cannot
read (rfc GHA-030). Credentials stay in the registry cache's memory, per
runner, until the runner is gone; never on disk, never logged.

Which logins reach the cache:

| Where the job logs in | Login works | Cached private pulls |
|---|---|---|
| a step on the runner | yes | yes |
| inside a `container:` job (docker CLI in the image, `HOME=/github/home`) | yes | yes |
| a container that mounts the runner's `~/.docker` | yes | yes (same file) |
| `container:` / `services:` `credentials:` | yes (the runner logs in) | yes (rfc GHA-030) |
| own `DOCKER_CONFIG` elsewhere, or a credential helper the job configures | yes | no: pulled directly |
| a dind daemon started by the job | yes, against that daemon | never: it doesn't know the cache |

"Pulled directly" means just that: the registry cache refuses an image it
can't verify for this runner and the runner's Docker pulls it from the
registry with the job's credentials, as without the cache.

For `container:` / `services:` `credentials:` (rfc GHA-030) the runner logs
in with a temporary config `_work/_temp/.docker_<GUID>/config.json`, pulls,
then deletes it. The watcher discovers these configs by glob and relays them
while they exist; because the pull can start before the relay lands, the
cache gives an anonymous 401/403 a grace (10 s) for credentials to
arrive and then retries with them. A private pull with no credentials at all
is refused as before, after the grace.

**Bypass**: per profile with `runner.registries: ~`; per job with
`sudo runbox-registries off` as the first step (`runbox-registries show` lists the
routing).

**Failures**:
- registry cache down or unreachable → Docker falls back to the registry directly
  with the job's own credentials.
- **registry down** (timeout, connection error, 5xx; never on 401/403/404) →
  with `registryCache.staleOnError` (default on) the registry cache serves the cached
  image: public images (ones it once fetched without credentials) to any
  runner, private ones only to a runner that already pulled them, as long as
  the last successful check is within `registryCache.staleMaxAge` (default 7 days).
  Counted as `runbox_registry_cache_stale_served_total`.
- cache full (hard cap) → images pass through without being stored. The cap
  is exact: committed plus in-flight bytes, checked per written chunk, so
  neither one large layer nor parallel pulls overshoot it.

**Storage**: limit `registryCache.storage.limit`. `cap: hard` (default) puts
the cache on an ext4 image of exactly the limit (`storage.image`, default
`<dir>.img`, sparse unless `preallocate`), loop-mounted at `registryCache.dir`
by `runbox-registry-cache-storage.service`, so it can never use more disk; the
cache itself also never stores beyond the limit. This needs an explicit
limit (the free-space default would change the image size). A larger limit
grows the image online; a smaller one is refused. `storage.image: none`
keeps a plain directory; `cap: soft` lets the sweeper enforce the limit. The
loop device uses direct I/O (big writes close to native and steady instead
of 52–233 MB/s; an image mounted by an older version is switched online,
without a remount, when `runbox-registry-cache-storage` next runs; see
[what a managed image costs](#filesystem-for-the-cloned-volume)).

**Eviction**: the sweeper runs every `sweepInterval`, and right away when
the hard cap refuses a write (at most every 10 s). It works on **whole
images** (a manifest or index with all it references) and deletes their
files from disk:

1. **TTL**: an image unused for its `maxAge` (default
   `eviction.maxAge`, 30 days; counted from the last pull) is deleted.
2. **Orphans**: objects no cached image references any more, after the
   default `maxAge`.
3. **Full**: above `highWater` %, whole images go in `strategy` order (`lru`:
   least recently used; `oldest`: first stored; `ttl`: never by size, only
   TTLs) until `lowWater` %.

A layer still used by another cached image is never deleted with the first.
**Pinned** images are never evicted, by TTL or size; the hard cap still
holds (when pins fill the cache, new images pass through uncached; pins above
the limit refuse to start, above half of it warn).

**Per-image rules** (`registryCache.rules`, rfc
[GHA-010](rfc/archive/GHA-010-registry-cache-per-image-rules.md)): first
`match` (regexp on `<registry>/<repo>`, e.g. `docker.io/library/busybox`)
wins, and overrides only what it sets:

```yaml
registryCache:
  eviction: {maxAge: 30d, exclude: ['^docker\.io/library/alpine$']}   # defaults
  staleOnError: true
  rules:
    - {match: '^ghcr\.io/my-org/.+-pr-', eviction: {maxAge: 1d}}
    - {match: '^ghcr\.io/my-org/', staleOnError: false, upstreamTimeout: 10s}
    - {match: '^docker\.io/library/postgres$', eviction: {pin: true}}
    - {match: '^docker\.io/huge/ml$', cache: false}
```

| Rule key | Default from | Meaning |
|---|---|---|
| `eviction.maxAge` | `eviction.maxAge` | TTL since last use (`7d`, `36h`, ...) |
| `eviction.pin` | `eviction.exclude` | never evicted (excludes `maxAge`) |
| `staleOnError`, `staleMaxAge` | same keys | outage behaviour for these images |
| `upstreamTimeout` | same key | upstream manifest check timeout |
| `cache` | `true` | `false`: pass through, never stored |

`eviction.exclude` entries act as pin rules ahead of `rules`. A layer shared by
images of different rules follows the most protective one (pin, then the
longest `maxAge`). An image deleted by its TTL can't be served during an
outage, so the outage window is `min(maxAge, staleMaxAge)` (a rule with
`staleMaxAge > maxAge` logs a warning). Which images belong to which rule, and
their last use, survive restarts (`<dir>/meta.json`). Metrics:
`..._rule_bytes{rule}`, `..._pinned_bytes`,
`..._evicted_by_reason_total{reason="ttl|full|orphan"}`.

**Setup** (once, after `deploy/install.sh`):
```bash
# config: registryCache.enabled: true, runner.registries: [docker.io, ghcr.io, ...]
sudo ./deploy/install-registry-cache.sh /etc/runbox/config.yaml   # user, units, config copy
sudo systemctl enable --now runbox-registry-cache-storage runbox-registry-cache
sudo systemctl restart runbox   # opens the port for runners; -check probes the registry cache
```
Re-run `install-registry-cache.sh` after config changes (the registry cache reads a copy,
`/etc/runbox/registry-cache.yaml`, so the main config stays root-only).
The unit uses `ProtectHome=yes`: the registry cache binary must live outside `/home`
(the installer's `/usr/local/bin/runbox` is fine).
The registry cache runs as `runbox-registry-cache` with no Docker access, no capabilities and a
read-only filesystem except its cache dir (`deploy/runbox-registry-cache.service`). The
disk image is mounted by a separate root oneshot,
`runbox-registry-cache-storage.service`, so the mount is in the host's mount
namespace (the sandboxed unit's own namespace would hide it). The
daemon reaches the cache only over the control socket; runners only over
`registryCache.listen` on the runner network. With `listen: auto` (default)
the cache binds the address the daemon announces on the control socket
(the runner network's gateway IP:5500), remembered in
`/var/lib/runbox-registry-cache/listen.json` across restarts (rfc GHA-020).

## The runner image

`runner.image` must be built from [`image/`](image): the official
`ghcr.io/actions/actions-runner` plus a startup script that launches a private
`dockerd` before the runner (the official image ships Docker binaries but expects
an external daemon), Compose, `iptables`/`nftables`, `tini`, a few build tools, and
the job-started hook for repo volumes, and the registry cache client
(`docker-credential-runbox`, `runbox-registries`). It is built from the tool root
(`docker build -f image/Dockerfile .`), because the credential helper is built
from `cmd/`. Any image with the same contract works, but
the release workflow publishes this one as
`ghcr.io/bigbadbyte/runbox/gha-runner:<version>` (releases up to 0.23.0:
`ghcr.io/bigbadbyte/lib-devops/gha-runner`), and each binary's default
`runner.image` is the image of the same release.

**A private runner image** (rfc GHA-028): set `runner.imageAuth.username`
and a password/token (`passwordFile`, env
`RUNBOX_RUNNER_IMAGEAUTH_PASSWORD`, or inline `password`; exactly
one), per profile. The daemon pulls the runner image itself (the Docker API
never reads `~/.docker/config.json`), so without these a private image only
works if pulled on the host by hand. The credentials go to the image's
registry only, are masked by `-print-config`, and never reach a runner or a
job. GHCR: a token with `read:packages`. See
[`examples/17-private-runner-image.yaml`](examples/17-private-runner-image.yaml)
(and the order for making a public image private).

## GitHub authentication

| Method | Config | Notes |
|---|---|---|
| **GitHub App** (recommended) | `app.clientID` (or numeric App ID), `app.installationID`, and the key as `app.privateKeyFile` **or** inline `app.privateKey` | Org permission *Self-hosted runners: Read & write*. Cloned volume rules on `refs`/`protectedRef` also need repository *Actions: Read* (+ *Contents: Read* for `protectedRef`), see [permissions](#cloned-volume-github-permissions). Short-lived installation tokens, rotatable key, not tied to a person. |
| Personal access token | `token` (prefer env `RUNBOX_TOKEN`) | Org: classic PAT with `admin:org` (an org owner's); repo-level: fine-grained PAT with *Administration: Read & write* on the repo. Tied to a user; expires. |

The private key: set exactly one of `app.privateKeyFile` (path, read at startup)
and `app.privateKey` (inline PEM in YAML, `--app.privateKey`, or
`RUNBOX_APP_PRIVATEKEY`). Both are refused; a profile that inherits the
root's file and wants an inline key sets `privateKeyFile: ""`. Inline keys are
never printed by `-print-config`, but they live wherever the config lives
(backups, copies, process list when passed as a flag); the env variable or a
0600 file keeps them out of the config.

A profile inherits the root's credentials. To switch a profile from the
root App to a token, clear the App with an explicit null - App and token
together are refused:

```yaml
aux:
  acme:
    url: https://github.com/acme-corp
    app: ~            # don't inherit the root App
    # token from env: RUNBOX_AUX_ACME_TOKEN=github_pat_...
```

In general `key: ~` in a profile resets an inherited value to its default
(`labels: ~`, `runner.resources: ~`, `volumes.<name>: ~` drops a volume,
`volumes.<name>.<field>: ~`). Nulls work in YAML only; on the CLI/env set
the empty value instead (e.g. `--aux.acme.app.clientID=`).

## CI drivers

`driver:` (per profile, default `github`) selects the CI system. The daemon is
split so that only `internal/driver/<name>` knows a CI system: it turns a profile
into a `ci.Pool` that reports demand and job events and issues single-use runner
registrations; the scaler, container runtime, volumes, profiles and metrics are
shared. Each driver also defines a runner-image contract, declared by the image
label `io.github.bigbadbyte.runbox.contract` (`github/v1` for `image/`) and checked at
startup: an image declaring a different contract is refused (images without the
label are accepted unchecked).

Today only `github` is implemented. The plan for GitLab, Bitbucket and Jenkins,
including version pinning of driver libraries and in-image agents, is
[`rfc/backlog/GHA-002-multi-ci-drivers.md`](rfc/backlog/GHA-002-multi-ci-drivers.md).

## Platforms

Release binaries: `runbox-<ver>-linux-amd64`, `-linux-arm64`, `-darwin-arm64`.
(One file per platform: an executable is either ELF or Mach-O, so a single
multi-arch file isn't possible.) The runner image is one multi-arch image
(`linux/amd64`, `linux/arm64`); Docker picks the right one.

| Feature | Linux (amd64, arm64) | macOS (arm64) |
|---|---|---|
| Profiles, labels, limits, metrics | yes | yes |
| `volumes.shared`, extra volumes, read-only modes (`rx`, `r-x`...) | yes | yes |
| `nosuid,nodev` on `volumes.shared` | yes | **no** (warning logged) |
| Volume modes without `x` (noexec) | yes | **no**: rejected at startup |
| `volumes.repo`, `volumes.workflow` (per-job volumes) | yes | **no**: rejected at startup |
| network + firewall (the daemon as root; `deploy/setup-network.sh` legacy) | yes | runs inside the Docker VM |

Why: those features mount into the kernel that runs the runner containers
(`open_tree`/`mount_setattr` ID-mapped mounts, noexec staging mounts). On macOS
there is no container kernel: Docker engines (OrbStack, Colima, Lima, Docker
Desktop) run in a Linux VM, which a macOS process can't mount into. `-h` prints
the matrix for the binary you run.

**On macOS, runners are Linux arm64 containers**, not macOS: target them with
`runs-on: [self-hosted, linux, arm64]` (see
[`examples/11-macos.yaml`](examples/11-macos.yaml)). Sysbox has the same
contract on arm64 (official `sysbox-ce_<ver>.linux_arm64.deb`, supported since
v0.5.0): install it inside the VM for the same isolation as on Linux servers.
If you need the features above on a Mac, run the `linux-arm64` binary inside
the VM instead of `darwin-arm64` on the host. Native macOS jobs (Xcode, signing)
would need a different runtime (one macOS VM per job); see `rfc/backlog`.

### Runtimes (`runner.runtime`)

`runner.runtime` names a registered runtime backend (rfc GHA-022); config load
rejects an unknown name and every configured feature the backend lacks
(naming the key), on top of the platform checks above. The table is generated
from the backend registry (a test fails if it is stale); `-h` prints it too.

<!-- runtimes:begin -->
| Capability | `host` | `runc` | `sysbox-runc` |
|---|---|---|---|
| Isolation | process | container | container+userns |
| Nested Docker (own `dockerd`) | yes | yes | yes |
| Nested namespaces in jobs (bwrap) | yes | yes | **no** |
| `volumes.repo`, `volumes.workflow` (per-job) | **no** | **no** | yes |
| `volumes.shared`, extra volumes | yes | yes | yes |
| noexec/nosuid/nodev volumes | yes | yes | yes |
| `runner.resources.max.diskMB` | **no** | yes | yes |
| `runner.resources.min` floors | yes | yes | yes |
| `runner.resources.max.io*` | **no** | yes | yes |
| Per-runner resource metrics | yes | yes | yes |
| `runner.sticky` (state kept between jobs) | yes | yes | yes |
| With `user:` | yes (root parent serves runner starts) | yes | yes |
<!-- runtimes:end -->

Choosing one (rfc GHA-017). Use `sysbox-runc` unless a workload can't run
under it; known case: anything using bubblewrap-style nested namespaces
(`bwrap --proc /proc` fails under Sysbox, see
`docs/spikes/sysbox-proc-mount-2026-11`, upstream
[nestybox/sysbox#1058](https://github.com/nestybox/sysbox/issues/1058)).

| | `sysbox-runc` (default) | `runc` | `host` |
|---|---|---|---|
| Runner is | unprivileged container, own user namespace | container, all capabilities but `SYS_MODULE`/`SYS_RAWIO`/`SYS_BOOT`, seccomp/AppArmor off, no user namespace | process tree on the host in its own mount/pid/uts/ipc/cgroup namespaces, a systemd service under the profile slice |
| Root filesystem | the image (container layer) | the image (container layer) | copy-on-write overlay of the image, per runner |
| Host block devices | none | none (Docker's device cgroup) | none (`DevicePolicy=closed`) |
| `/sys`, kernel sysctls | read-only | read-only (the image's entrypoint re-protects `/proc`) | read-only |
| `rm -rf /` or `apt-get remove` in a job | runner only | runner only | runner only (its overlay upper) |
| A job deliberately escaping (it is root with `SYS_ADMIN` in the runner) | stopped (user namespace) | **not stopped** | **not stopped**; stopped with `runner.sandbox.host.userns` |
| Daemon with `user:` | drops root | drops root | drops root; the root parent only starts/stops runners for it (closed command set over an inherited socket) |

Measured on bbb-invoices: `docs/spikes/runtime-runc-2026-11/`,
`docs/spikes/runtime-host-2026-11/`. Everything each runtime blocks (and
what blocks it): [`docs/confinement.md`](docs/confinement.md).

`runc` and `host` are for **trusted jobs only**: a profile may use them only
when the root lists them in `runner.allowedRuntimes` (the acknowledgement;
default `[sysbox-runc]`), and the daemon logs a WARN per such profile and
exports `runbox_runtime_info{runtime,confinement}`. Give such a
profile its own labels so only the jobs meant for it land there, e.g.
[`examples/15-trusted-nested-runner.yaml`](examples/15-trusted-nested-runner.yaml)
(`runc` next to Sysbox) and [`examples/16-host-runtime.yaml`](examples/16-host-runtime.yaml)
(`host`).

`runner.sandbox.host.userns` (root only, rfc GHA-026 §5) gives a `host`
runner its own user namespace: root in the runner is an unprivileged uid on
the host, so a deliberate escape is stopped like with `sysbox-runc`, while
bubblewrap and nested namespaces keep working. The runner gets its own
network namespace (the holder's interface is moved into it); its writes are
owned by its range's base uid on the host. Each running runner takes one of
64 ranges of 65536 ids from 1879048192 (0x70000000), chosen by the root side
(the daemon, or with `user:` its root parent). The block must be reserved
in `/etc/subuid` and `/etc/subgid` with the line
`runbox-host-runners:1879048192:4194304`, so `useradd` and other tools never
hand it out. `deploy/install.sh` adds it; the preflight refuses to start
without it or when another entry overlaps it. Not yet: `volumes.*` on a
userns runner (the mapped job uid can't write host dirs owned by uid 1001;
rfc GHA-025).

Routing: GitHub sends a job to any scale set that has **all** of its
`runs-on` labels. `runs-on: self-hosted` therefore matches every profile
carrying `self-hosted`, including trusted `runc`/`host` ones. Give each
such profile a label of its own (e.g. `[userns-host]`, without
`self-hosted`) and route normal jobs to the default profile by its name or
label (e.g. `runs-on: bbb-ci`).

**The runner's filesystem** (`runner.sandbox`, rfc GHA-026, every runtime;
free per profile except `host.*`):

```yaml
runner:
  sandbox:
    tmpMB: 4096          # /tmp as a tmpfs of this size (counts against the runner's memory)
    tmpNoexec: true      # nothing runs from /tmp (container runtimes: needs tmpMB)
    shmMB: 1024          # /dev/shm (Docker's default: 64 MiB)
    readOnly: [/etc/ssl/certs]   # read-only inside the runner, even for root there
    host: {dir: /var/lib/runbox-host-runners, runMB: 512}   # runtime host; root only
```

Unset keys leave the runner exactly as before. What can't be configured, on
purpose: read-only `/sys` and kernel sysctls, no host block devices (the
host protection).

**Sticky runners** (`runner.sticky.enabled`, rfc GHA-026, every runtime):
the profile's runner keeps its whole state from job to job - installed
packages, its own Docker images and volumes, the work dir. The profile is
dedicated to one repo or workflow (own labels; GitHub decides which runner
gets a job only after the runner is up, so the state can't be chosen per
job) and has `maxRunners: 1` (one state). Each job still gets a fresh,
single-use GitHub registration. Containers: the runner is committed to
`runbox-sticky/<profile>_<scale set>` on removal, Docker data and work dir are
named volumes; host: the overlay upper is kept under
`<runner.sandbox.host.dir>/sticky/`. Dropped automatically when the runner
image changes, a runner fails to start or hits a `start`/`job` timeout;
by hand: `runbox -config ... -profile <p> -sticky-reset`. Like
`volumes.shared`, state passes between jobs: trusted workloads only.

The runner image declares the runtimes it supports in the label
`io.github.bigbadbyte.runbox.runtimes`; preflight refuses a runtime the image
doesn't list (images before it: `sysbox-runc` only). `host` runners live in
`/var/lib/runbox-host-runners` (the unpacked image per image id, at most 3
kept, and one directory per runner); their units are
`runbox-host-runner-<holder id>.service`. Each also has a small "holder"
container on the runner network: its address, firewall, DNS and labels are
the runner's.

## CI/CD and versioning

- **Version**: [`VERSION`](VERSION), SemVer, checked with `scripts/semver.bash --check`.
- **PR checks** (`.github/workflows/pr.yaml`, every PR; on `main` everything
  but `docs/`, `rfc/` and Markdown other than this README): VERSION is valid
  SemVer, a warning when code changed without a VERSION bump or the version is
  already tagged; gofmt, vet, race tests, schema freshness, build, shellcheck, and
  a build (no push) of the runner image.
- **Release** (`.github/workflows/release.yaml`, on `main` for
  the same paths): runs the tests; releases only when `VERSION` differs from the
  latest `v*` tag (or on manual dispatch). Versions are immutable
  (rfc BASE-001): if the git tag, the GHCR image tag or the GitHub Release of that
  version already exists, it fails **before** publishing anything.
- **Artifacts of version V**:
  - git tag `vV` on the released commit (up to 0.23.0, in lib-devops: `gha-scaleset-vV`)
  - runner image `ghcr.io/<owner>/<repo>/gha-runner:V` (+ `:V-<ts>-<sha>`, `:latest`),
    multi-arch `linux/amd64` + `linux/arm64`
  - GitHub Release `vV`: `runbox-V-{linux-amd64,linux-arm64,darwin-arm64}`
    (default `runner.image` = the image of the same release), the config schema, a
    deploy tarball (deploy/, examples/, schema, README, LICENSE, NOTICE) and `SHA256SUMS`
- PR checks also cross-compile every release platform, vet for darwin, and build
  the runner image for both architectures.
- **Runners**: the repository variable `RUNS_ON` (e.g. a runbox pool's label),
  else GitHub-hosted `ubuntu-latest`. **PRs from forks always run on
  `ubuntu-latest`**, whatever `RUNS_ON` says: their code is untrusted and never
  reaches a self-hosted pool. Also keep "Require approval for all outside
  collaborators" on (Settings → Actions → General).

To release: bump `VERSION` in the PR, merge.

## Deploy

Prereqs on the host: Docker with `live-restore`, Sysbox (`sysbox-runc`).
For a cloned volume also `btrfs-progs` (or `zfsutils-linux` with
`backend: zfs`); see [Filesystem for the cloned volume](#filesystem-for-the-cloned-volume).
**Nothing below restarts Docker.**

1. **GitHub App** (on your org): Settings → Developer settings → GitHub Apps → New.
   Permissions: *Organization → Self-hosted runners: Read & write* (nothing else; add
   *Repository → Actions: Read* and *Contents: Read* only for a cloned volume with
   `refs`/`protectedRef` rules). Install it
   on the org. Note the **Client ID** (or App ID), the **Installation ID** (URL of the
   installation page), and generate a **private key**.
2. Get the binary and deploy files: a release's `runbox-V-linux-<arch>` and
   `runbox-V-deploy.tar.gz`, or build them (`make dist`: `bin/runbox`,
   static, tests run first) and copy the checkout to the host.
3. On the host, in the unpacked deploy files:
   ```bash
   sudo ./deploy/install.sh                          # installs binary/unit, builds image, creates /srv/runbox/{shared,repos}
   sudo install -m 0600 app.pem /etc/runbox/app.pem
   sudo $EDITOR /etc/runbox/config.yaml        # add `user: runbox` to run unprivileged
   sudo ./deploy/install-dns.sh /etc/runbox/config.yaml && sudo systemctl enable --now runbox-dns   # runner DNS forwarder
   sudo systemctl enable --now runbox          # first start creates network + firewall, announces listen addresses
   sudo runbox -config /etc/runbox/config.yaml -check
   journalctl -fu runbox
   ```
4. Point workflows at it: `runs-on: <scale set name>`. The scale set also answers
   its labels (default `[self-hosted, linux, x64]`): if another self-hosted runner
   answers the same labels, jobs with exactly those labels may land on either, so
   name the scale set in `runs-on`.

Copies of the config for `runbox-dns` / `runbox-registry-cache`:
`/etc/runbox/dns.yaml`, `/etc/runbox/registry-cache.yaml`
(re-run `install-dns.sh` / `install-registry-cache.sh` after config changes).

### Smoke test workflow

```yaml
name: bbb-ci smoke
on: workflow_dispatch
jobs:
  smoke:
    runs-on: bbb-ci
    steps:
      - run: id && nproc && free -g
      - run: docker run --rm hello-world
      - run: docker buildx version && docker compose version
      - run: |                      # must FAIL: no host access
          ! curl -s -m 3 http://10.213.0.1:8080/
          ! curl -s -m 3 http://172.17.0.1/
      - run: echo "$GITHUB_RUN_ID" > "$RUNNER_REPO_DIR/last-run" && cat "$RUNNER_REPO_DIR/last-run"
```

## Privileges, network and limits (rfc GHA-009)

The daemon starts as root and does all privileged setup itself:

1. **Network + firewall, detected.** The runner network (`runner.network`) is
   adopted if it exists, else created on the first free /24 in 10.213.0.0/16.
   Bridge, gateway IP and upstream DNS servers (systemd-resolved, else
   `/etc/resolv.conf` without loopback stubs, else Docker's `dns`) are
   detected. Runners reach the internet and the detected DNS servers; every
   private/special range (RFC1918, CGNAT incl. Tailscale, link-local,
   loopback, multicast) and the host itself are blocked (rejected, so
   connections fail at once instead of timing out), except the registry
   cache port, the DNS forwarder port (udp+tcp) and a legacy
   `runner.registryMirror` on the gateway IP. Their `listen: auto` resolves
   to that gateway IP here (rfc GHA-020). The **only** setting is the
   exception list:

   ```yaml
   network:
     allow: [10.20.0.15:5443, 10.30.0.0/24, 192.168.1.5:53/udp]   # <ip|cidr>[:port[/tcp|/udp]]
   ```

   Hostnames are refused (they would be resolved once and go stale), as are
   `0.0.0.0/0` and entries covering the runner subnet. If something can't be
   detected (no free /24, no DNS server, IPv6 on the network) the daemon
   refuses to start and says what. Rules are swapped in with no moment
   unfiltered; `-check` compares the installed rules with what the config
   generates. One summary line is logged, e.g. `firewall set up
   summary="network runbox (adopted) subnet=... bridge=... dns=... hostPorts=53,53/udp,5500 allow=..."`.

   `runbox` is just the default name (`runner.network`): on bbb-invoices it
   was created by the old `deploy/setup-network.sh` as `10.213.0.0/24` and
   is adopted; on a fresh host the daemon creates it.
2. **Slices** (`limits.cpus`, `limits.memoryMB`): `runbox-runners.slice` caps all
   runners together; each profile gets `runbox-runners-<profile>.slice` (its own
   `limits`, may only lower the root's). Created only when a limit is set.
3. **Directories** the unprivileged daemon writes to, owned by `user:`.
4. **Drop**: with `user: runbox` the daemon re-runs itself as that user
   (Docker via the `docker` group; `deploy/install.sh` creates the user), with
   the bounding set reduced to what it keeps and `no_new_privs`:

   | Configured | Capabilities kept |
   |---|---|
   | no volumes, no `runner.resources.max.diskMB` | none |
   | volumes or `runner.resources.max.diskMB` | `sys_admin` (mounts), `sys_ptrace` (ID-mapped attach into a runner's user namespace), `dac_override` + `chown` (dirs owned by runner uid 1001) |

   Root-only files (config, App keys, `runner.imageAuth.passwordFile`) are
   read by the root parent and handed over; the unprivileged daemon can't
   read them from disk. The root parent
   only waits and forwards signals - unless a profile uses `runtime: host`
   (rfc GHA-026): then the parent keeps root and serves the daemon over a
   socket pair it created before starting it (fd 3 in the daemon; no socket
   file, no listener, nothing else can reach it). It accepts exactly:
   unpack a runner image, prepare/clean up a runner's root, start/stop/query
   a runner's unit, read a small file inside a runner. Each by runner name
   (`[a-z0-9-]`) or image id; the parent builds every path itself, binds
   only the configured volumes and job slots, starts units only in the
   slices it created, and refuses anything else. The daemon then locks
   itself down (same capabilities as above, `no_new_privs`) before running
   any of its own code. If either side dies, the other exits; systemd
   restarts both. The binary itself must be reachable by
   that user (e.g. `/usr/local/bin/runbox`, as `deploy/install.sh`
   does); otherwise the daemon stops with "privilege drop impossible ...
   blocked at <dir>".

**Per-runner limits** (`runner.resources.max`, see also
[Runner resources](#runner-resources-min-and-max-rfc-gha-011)):

| Key | Effect |
|---|---|
| `cpus`, `memoryMB`, `pids` | CFS quota, `memory.max` (no extra swap), process limit |
| `diskMB` | the runner's own disk (its `/var/lib/docker` and `/home/runner/_work`) is an ext4 image of exactly this size (loop device with direct I/O), created at start and deleted with the runner; a job filling it gets "No space left" instead of filling the host |
| `ioReadMBps`, `ioWriteMBps` | bandwidth caps on the disk holding runner data (cgroup `io.max`) |
| `ioReadIOPS`, `ioWriteIOPS` | operations/s caps on that disk (cgroup `io.max` riops/wiops) |

Checked on bbb-invoices with a scratch daemon
([script](docs/spikes/gha-009-2026-11/e2e.sh),
[results](docs/spikes/gha-009-2026-11/e2e-results-bbb-invoices-2026-11-06.txt)):
unprivileged child with exactly the four capabilities, runner in its slice
(1.5 CPU / 1.5 GiB), 20 MB/s write cap, 1 GiB disk cap, private address
blocked, internet reachable, allow rule in place, disk image gone with the
runner.

## Runner resources: min and max (rfc GHA-011)

Every runner has a **max** (limits, as before) and optionally a **min**
(guarantee), much like a Kubernetes pod's `limits` and `requests`:

```yaml
host:                                   # root only
  capacity: {cpus: 0, memoryMB: 0, diskMB: 0}   # 0 = detected
  reserve:  {cpus: 2, memoryMB: 8192}           # never given to runners
runner:
  resources:
    min: {cpus: 8,  memoryMB: 16384}            # guaranteed
    max: {cpus: 30, memoryMB: 49152, diskMB: 81920, pids: 16384,
          ioReadMBps: 400, ioWriteMBps: 200, ioReadIOPS: 5000, ioWriteIOPS: 2000}
  timeouts: {admission: 30m}
  priority: 10
```

**Admission.** A runner starts only if its min fits into what's left of
`host.capacity - host.reserve` after the mins of every runner already there
(all profiles, idle or busy, until their container is confirmed gone).
Otherwise the job stays queued at GitHub, exactly as when `maxRunners` is
reached, and the daemon retries on every message and tick. It is accounting,
not measurement, so it doesn't flap; one safety net: a memory min also needs
that much `MemAvailable` (other services use memory too). Runners adopted
after a restart are booked at their profile's current min. A profile whose
min can never fit refuses to start; warm runners (`minRunners`) whose mins
don't all fit only get a warning.

**No starvation.** Waiting profiles queue by `priority` (higher first), then
first come. While one waits, another profile's runner only starts if the
waiting one still gets its room once the runners it's waiting for are done.
So a waiting 30-CPU job stops new 4-CPU runners from taking the room it
needs, but small runners may still use room it doesn't need, and nothing
running is ever stopped.

**Advertising what fits** (`runner.resources.advertise: admittable`, rfc
GHA-041; default `max`). GitHub assigns a job to a scale set while that scale
set reports capacity, and an assigned job is never handed back. By default a
scale set reports `maxRunners` on every poll, so a host whose room is booked
keeps being given jobs that only wait here, while another host with the same
labels may be idle. With `admittable` it reports its runners (and jobs it was
given that have no runner yet) plus how many more of its min fit on the host
now, by the same rules as admission: the room a waiting profile needs is not
offered. A full host then stops being given jobs and GitHub sends them to the
other scale sets with those labels. The value GitHub acts on can be one poll
(up to ~50 s) old, so a burst can still overfill a host a little; those jobs
wait here as before. All profiles of a host see the same free room, so their
sum may exceed it: each is told what fits for itself. Needs a min; without
one it reports `maxRunners`. Gauge `runbox_advertised_capacity`.

**Floors while running** (set by Docker at container create):

| Resource | min | max |
|---|---|---|
| CPU | `cpu.weight` from 1024 shares per guaranteed CPU: share under contention; idle CPU stays usable by anyone. With admission on, runners without a min get the shares of 0.1 CPU, so the weights stay proportional among runners (runtimes map shares differently: measured 12 CPUs -> weight 469 under sysbox-runc, 742 under runc) | CFS quota |
| Memory | `memory.low`: protected from reclaim | `memory.max`, no swap |
| Disk space | booked against free disk (needs `max.diskMB`) | ext4 image size |
| Disk I/O | I/O weight 100 per guaranteed CPU, only with the BFQ I/O scheduler (Docker writes `io.bfq.weight`; without BFQ it is skipped with a log line, Linux has no hard I/O floor anyway) | `io.max` bandwidth and IOPS |

`memory.low` only protects inside a protected parent, so with any min the
runners run in `runbox-runners.slice` (as with `limits.*`): the slice gets
`MemoryLow` = allocatable memory and `CPUWeight` = 100 x allocatable /
reserved CPUs against `system.slice` (other services, weight 100). Network
throughput is not shaped yet (rfc GHA-014).

**Without a min** nothing is booked and runners start whenever `maxRunners`
allows, exactly as before 0.11.0.

| | Kubernetes | runbox |
|---|---|---|
| guarantee / scheduling | `requests` | `runner.resources.min` |
| limits | `limits` | `runner.resources.max` |
| node allocatable | capacity - kube/system reserved | `host.capacity - host.reserve` |
| doesn't fit | pod Pending | job queued at GitHub |
| scheduler sees node capacity | yes | with `runner.resources.advertise: admittable` (else GitHub sees `maxRunners`) |
| priority | PriorityClass (+ preemption) | `runner.priority` (no preemption: nothing running is killed) |
| per job sizing | per pod | per profile (GitHub names the job only after the runner is up; use labels to route) |

Metrics: `runbox_host_allocatable{resource}`,
`runbox_host_booked{resource}`,
`runbox_admission_deferred_total{resource}` (`cpus`, `memory`, `disk`,
`memAvailable`, `reserved` = kept for a waiting profile),
`runbox_admission_wait_seconds`,
`runbox_admission_overdue_total` (waits beyond `runner.timeouts.admission`), and the prep
phase `admission` in `runbox_runner_prep_phase_seconds`. Each
deferral logs `no room for the runner's min, deferring` with what was
needed, what was free and who holds it. Example with a heavy and an
everyday profile on one host:
[examples/13-heavy-and-normal-on-one-host.yaml](examples/13-heavy-and-normal-on-one-host.yaml).

## Operations

| Task | Command |
|---|---|
| status / logs | `systemctl status runbox`, `journalctl -u runbox` |
| live runners | `docker ps --filter label=io.github.bigbadbyte.runbox.managed=true` |
| a runner's job log | `docker logs <container>` |
| drain (finish running jobs, accept no new) | `systemctl stop runbox` (busy runners finish) |
| change config | edit `-config` (or push to `config.src`), then wait `config.interval` or `systemctl reload runbox`; see the log line `config reloaded` (diff) or `runbox_config_reloads_total`. Keys of class *restart* restart the daemon gracefully by themselves |
| why a job waits for a runner (admission) | `journalctl -u runbox \| grep 'no room'`; `runbox_host_booked` vs `runbox_host_allocatable` |
| upgrade runner version | bump `RUNNER_VERSION` in `image/Dockerfile`, rebuild, update `runner.image` |
| remove scale set | `runbox -config ... -delete-scaleset` |
| registry cache status | `systemctl status runbox-registry-cache`, `curl -s --unix-socket /run/runbox-registry-cache/control.sock http://c/stats`, `findmnt /srv/runbox/registry-cache` |
| where the cache / DNS forwarder listen | `curl -s --unix-socket /run/runbox-registry-cache/control.sock http://c/listen`, `curl -s --unix-socket /run/runbox-dns/control.sock http://d/listen` |
| DNS forwarder status | `systemctl status runbox-dns`, `curl -s --unix-socket /run/runbox-dns/control.sock http://d/stats`, `curl -s '127.0.0.1:9464/metrics?segments=dns'` |
| which DNS a runner uses | `docker exec <runner> cat /etc/docker/daemon.json` (`dns`), `docker inspect -f '{{.HostConfig.Dns}}' <runner>` |
| DNS back to Docker's default | `runner.dns.use: host`, `systemctl reload runbox` (a graceful restart; new runners) |
| registry cache routing in a job | `runbox-registries show` (bypass: `sudo runbox-registries off`) |
| firewall as installed vs. config | `runbox -config ... -check` (logs `firewall ok summary=...`) |
| what runs where, resource use | `curl -s 127.0.0.1:9464/metrics?segments=runners` |
| grow the registry cache | raise `registryCache.storage.limit`, re-run `install-registry-cache.sh`, `systemctl restart runbox-registry-cache-storage runbox-registry-cache` |

## Upgrading

Busy runners survive daemon restarts, so upgrades don't kill jobs; restart
when no runner is idle-young (see Behaviour) or just restart. Releases are
immutable; keep the previous binary for rollback.

### Upgrading to 1.0.0

gha-scaleset became **runbox** (rfc RBX-001). Every name below changed; the
old one keeps working through 1.x (a warning where you set it), and goes in
2.0.0.

| What | Up to 0.23.0 | 1.0.0 | Through 1.x |
|---|---|---|---|
| binary | `gha-scaleset` | `runbox` | `/usr/local/bin/gha-scaleset` is a symlink |
| release assets | `gha-scaleset-V-*` | `runbox-V-*` | — |
| git tags | `gha-scaleset-vV` | `vV` | old tags stay |
| config env | `GHA_SCALESET_<KEY>` | `RUNBOX_<KEY>` | old read with a warning; new wins |
| metrics | `gha_scaleset_*` | `runbox_*` | both served (`metrics.legacyNames: true`, the 1.x default) |
| units | `gha-scaleset`, `gha-dns`, `gha-registry-cache(-storage)` | `runbox`, `runbox-dns`, `runbox-registry-cache(-storage)` | `migrate-1.0.0.sh` swaps them |
| users | `gha-scaleset`, `gha-dns`, `gha-registry-cache` | `runbox`, `runbox-dns`, `runbox-registry-cache` | renamed in place (same uid/gid) |
| config dir | `/etc/gha-scaleset` | `/etc/runbox` | old path is a symlink |
| state, runtime dirs | `/var/lib/gha-scaleset`, `/run/gha-scaleset` | `/var/lib/runbox`, `/run/runbox` | upgraded hosts keep the old dirs |
| runner network | `gha-ci` | `runbox` | default stays `gha-ci` where 0.2x state exists |
| firewall chains | `GHA-CI`, `GHA-CI-IN` | `RUNBOX`, `RUNBOX-IN` | old chains removed at the first start |
| host runners dir | `/var/lib/gha-host-runners` | `/var/lib/runbox-host-runners` | default stays old where it exists |
| registry cache dir | `/srv/gha/registry-cache` | `/srv/runbox/registry-cache` | default stays old where it exists |
| slices, host units | `gha-runners*.slice`, `gha-host-runner-*` | `runbox-runners*.slice`, `runbox-host-runner-*` | runners of 0.2x still found |
| runner names | `gha-<name>-…` | `rbx-<name>-…` | leftovers of `gha-` runners still cleaned up |
| container labels | `io.bbb.gha-scaleset.*` | `io.github.bigbadbyte.runbox.*` | both written, either read |
| runner image contract | `GHA_RUNNER_DNS`, `GHA_REGISTRY_CACHE_*`, `/run/gha-phases`, `/_gha/creds`, `gha-registries` | `RUNBOX_DNS`, `RUNBOX_REGISTRY_CACHE_*`, `/run/runbox-phases`, `/_runbox/creds`, `runbox-registries` | daemon and image each speak both: any 0.2x/1.x pairing works |
| sticky state | `gha-sticky/…` | `runbox-sticky/…` | starts fresh once; `docker image rm gha-sticky/…` and `docker volume rm gha-sticky-…` to reclaim the space |

Unchanged: the runner image name `gha-runner` (now
`ghcr.io/bigbadbyte/runbox/gha-runner`), every config key, metric label
names, the scale set and its labels.

**In place, on a host running 0.2x** (from the unpacked 1.0.0 release):

```bash
sudo ./deploy/migrate-1.0.0.sh            # dry run: lists every step, changes nothing
sudo ./deploy/migrate-1.0.0.sh --apply    # refuses while runners run; --force to go ahead (busy runners are adopted)
```

It installs the binary, renames the users and units (drop-ins come along),
moves `/etc/gha-scaleset` to `/etc/runbox`, and pins the live state
(state and runtime dirs, the cache dir) to the old paths with drop-ins, so
running runners, their disk images and the cache stay where they are. It
backs everything up under `/var/backups/runbox/migrate-1.0.0-<time>/` and
writes `undo.sh` there. Running it twice is harmless.

Then, at your pace:
- dashboards, alerts, recording rules: `gha_scaleset_` → `runbox_`; then
  `metrics.legacyNames: false` (halves the scrape);
- systemd drop-ins and scripts: `GHA_SCALESET_` → `RUNBOX_` (the daemon
  logs a warning for each old name it reads);
- workflows: `sudo gha-registries off` → `sudo runbox-registries off`,
  `/etc/gha-scaleset/buildkitd.toml` → `/etc/runbox/buildkitd.toml` (the old
  names exist in the 1.0.0 image, not in 2.0.0);
- two daemons on one runner network: upgrade both (a 0.2x daemon would
  recreate the old chains next to the new ones).

The binary alone works too (no migration): with the 0.2x units it uses the
0.2x dirs, users and network; only the new names it creates (chains, slices,
runner names, labels) are new.

**0.23.0**: capacity advertising (rfc GHA-041), opt-in per profile with
`runner.resources.advertise: admittable` (default `max`: unchanged). The scale
set then tells GitHub on every poll only what its host can admit now, so a full
host stops being given jobs and GitHub queues them for the next scale set with
room. Measured on two hosts with 12 jobs, 3 fitting per host: 0 refused runner
starts vs. 6 jobs stuck on the host advertising `max`. Reloads live; no image
change. New gauge `gha_scaleset_advertised_capacity`. Upgrade: binary only.

**0.22.0**: early per-job volume attach (rfc GHA-038): a job no longer waits one
GitHub long-poll (~45 s) for its repo and workflow volumes. Needs both the 0.22.0 binary and
runner image `gha-runner:0.22.0` (the hook's job claim); with an older image the
daemon behaves as before. New metric `gha_scaleset_volume_early_attach_total`.
No config change. Alerts worth adding: `mismatch` or `expired` > 0 (a runner was
killed because its claim and GitHub disagreed).

**0.21.3**: cloned volumes get a second prepare step type, `owner` (rfc GHA-037):
`{type: owner, uid: 1001, gid: 1001}` chowns the staged base, so a base taken from
a `container:` job (root) is not root-owned for the next job. Add it to work-dir
volumes; `files` steps and old configs are unchanged. The runner image is
unchanged in content (`gha-runner:0.21.3` is the same Dockerfile, rebuilt).

**0.21.2**: runner image only. The job-started hook no longer prints
`/run/gha-phases: Permission denied` when its timing marker isn't writable
(e.g. the hook run on its own); the marker stays best effort and silent.
Set `runner.image` to `gha-runner:0.21.2`.

**0.21.1**: versions are logged: the daemon logs its version at start, each
`runner started` and `job summary` line names the runner image and its version,
new metric `gha_scaleset_runner_image_info{image,version}`; the runner image
carries its version (`/etc/gha-runner-version`, `$GHA_RUNNER_VERSION`, labels
`io.bbb.gha-scaleset.runner-version`/`-revision`; `make image` sets them).
And a runner image fix. **The runner images 0.20.0 and 0.21.0 fail
every job that uses per-job volumes (`repo`, `workflow`) whenever the volume
isn't attached at the hook's very first check** ("A job started hook ... exit
code 1", no other message): the hook's poll counter (`((i++))`) evaluated to
false under `set -e` and ended the hook. Set `runner.image` to
`gha-runner:0.21.1` (or stay on `gha-runner:0.19.2`); daemon binaries are
unaffected. A regression test now runs the hook script.

**0.21.0** (rfc GHA-032, GHA-033, GHA-034): no config change needed;
everything new is opt-in.
- **Cloned volumes**: any volume with `source.clone` gives each runner a
  writable copy-on-write clone of a shared base that trusted finished jobs
  refresh, e.g. a pre-warmed `/var/lib/docker` (see
  [Cloned volumes](#cloned-volumes-eg-a-pre-warmed-varlibdocker),
  example 19). Needs `btrfs-progs` (or zfs) on the host; `image.size` lets
  the daemon create the btrfs pool as an image file (no spare disk needed).
  Refresh rules on `refs`, `protectedRef` or `fork` need the GitHub App's
  repository permission *Actions: Read* (+ *Contents: Read* for
  `protectedRef`); the daemon checks them at start.
- **Volume `flags`** (`ro`, `noexec`, `nosuid`, `nodev`; `suid`, `dev` with
  `unsafe`) on every volume.
- **Loop devices use direct I/O** (registry cache image, runner disk caps):
  an image mounted by an older version is switched online when
  `gha-registry-cache-storage` next runs, no remount.
- New metrics `gha_scaleset_volume_*`; `gha_scaleset_queue_length` gains
  `reason="space"`. New flag `-volume-rollback <volume>`.

**0.20.0** (rfc GHA-035): no config change needed. New metric
`gha_scaleset_queue_length{reason}`; per-job volumes attach faster (runner
image `gha-runner:0.20.0`).

**0.19.0** (rfc GHA-028, GHA-029, CFG-001): no config change needed.
- **Config reload in-process.** The config is re-read every
  `config.interval` (default 5m) and on `systemctl reload gha-scaleset`
  (the unit gains `ExecReload`: re-run `deploy/install.sh` or copy
  `deploy/gha-scaleset.service`, then `systemctl daemon-reload`). Most
  changes apply without a restart; keys that need root restart the daemon
  gracefully by themselves (exit 75, `Restart=always`), busy runners are
  adopted. See [Config reload and config from git](#config-reload-and-config-from-git-rfc-gha-029).
  To keep the old behaviour (only at start): `--config.interval 0`
  (SIGHUP still reloads). `key: ~` keeps its meaning.
- **Config from git** (`--config.src.*`, CLI/env only; example 18).
- **Private runner image**: `runner.imageAuth` (example 17).
- `-h` and the schema show each option's reload class. New metric
  `gha_scaleset_config_reloads_total{result}`.
- Before, a SIGHUP to the daemon ended it (systemd restarted it); now it
  means "reload the config".

**0.17.0 (rfc GHA-026)**: new `runner.sticky`
(state kept between jobs, `-sticky-reset`) and `runner.sandbox`
(`tmpMB`, `tmpNoexec`, `shmMB`, `readOnly`, root-only `host.dir`,
`host.runMB`); unset = unchanged runners. `user:` now works with `runtime:
host` (privilege helper, see Privileges). Also: `runner.maxLifetime`,
`runner.idleTimeout` and `runner.resources.maxWait` moved to
`runner.timeouts.lifetime`, `.idle` and `.admission`. The old keys (YAML,
`--flags`, `GHA_SCALESET_*` env, also per aux profile) still work and log a
deprecation warning naming the new key; they are removed in 0.18.0. Setting
an old and its new key together is an error. New, off by default:
`runner.timeouts.start`, `runner.timeouts.job`; `runner.timeouts.stop`
replaces the fixed 30 s removal timeout (default 30s).

**0.16.0** (rfc GHA-022, GHA-017): no config change
needed; Sysbox runners behave as before. New: `runner.runtime` is per
profile and may be `runc` or `host` when the root lists it in
`runner.allowedRuntimes` (see [Runtimes](#runtimes-runnerruntime),
examples 15 and 16). Those need the runner image of this release (label
`io.bbb.gha-scaleset.runtimes`, the confine step in its entrypoint);
preflight refuses them with older images. Containers get the label
`io.bbb.gha-scaleset.runtime`; runners started before it are adopted as
`sysbox-runc`. New metric `gha_scaleset_runtime_info`. `-print-schema`
gains the `runner.runtime` enum. With `runtime: host`, the unit's
`Requires=sysbox.service` can go if no profile uses Sysbox.

**0.15.1** (rfc GHA-021): runner image only. The runner's Docker config no
longer names a credential helper (`credsStore: "gha"`), so containers that
mount `~/.docker` (fixture/tool images, `docker:cli`) pull again instead of
failing with `docker-credential-gha: executable file not found`. Logins are
relayed to the registry cache by a watcher instead. Raise `runner.image` to
`gha-runner:0.15.1` and restart; workarounds such as a separate plain
`DOCKER_CONFIG` for those jobs can stay or go.

**0.15.0** (rfc GHA-020): `dns.listen` and `registryCache.listen` default to
`auto` (the runner network's gateway IP, detected by the daemon and announced
to the services). An explicit address keeps working unchanged. Re-run
`install-dns.sh` and `install-registry-cache.sh` (units gain a
`StateDirectory`; the scripts also refresh the services' config copies)
**before** restarting `gha-dns`, `gha-registry-cache`, then `gha-scaleset`:
a copy older than 0.11.0 still has removed keys (`runner.memoryMB`, ...),
which the new binary refuses, so the service would not start. Until the daemon has announced the address once, a service
with `auto` is not bound (runners use their fallback: direct DNS, direct
pulls). More DNS statistics (see Runner DNS forwarder).

**0.14.0** (rfc GHA-018) adds the runner DNS forwarder, **on by default**:
new runners (and their jobs' containers) resolve through it. Install it
(`deploy/install-dns.sh`, `systemctl enable --now gha-dns`) before or
right after restarting gha-scaleset; until it runs, runners use the fallback
(the host's resolvers, as before). To keep the old behaviour:
`runner.dns.use: host` (or `dns.enabled: false`). The runner image reads
`GHA_RUNNER_DNS` (older images ignore it: their nested containers keep
Docker's DNS). `aux.root` and `aux.default` stay reserved.

**0.13.0** (rfc GHA-017) changes metric labels, not config:

| Before | Now |
|---|---|
| `profile="default"` | `profile="root"` |
| labels `profile, scale_set, …` | `profile, scale_set, driver, …` on every per-profile, runner, job and per-run series |
| `aux.root` allowed | refused (reserved, like `aux.default`) |

Series start anew once (new label set). Fix dashboards, recording rules and
alerts that match `profile="default"` or an exact label set, e.g.
`sum without (driver) (…)` to keep old aggregations. Per-run observations
stored by 0.12 (`per-run-metrics.json`) have the old label set: they are
dropped at start (logged), new runs are kept as before.

**0.11.0** moved the per-runner limits under `runner.resources.max`
(rfc GHA-011). The old keys are **removed**: the daemon refuses to start and
names the replacement, in YAML (root and `aux.*`), flags and env:

| Before | Now |
|---|---|
| `runner.cpus`, `memoryMB`, `diskMB`, `ioReadMBps`, `ioWriteMBps` | `runner.resources.max.<same name>` |
| `runner.pidsLimit` | `runner.resources.max.pids` |
| `runner.ioWeight` | gone: the I/O weight follows `runner.resources.min.cpus` (100 per guaranteed CPU; only with the BFQ I/O scheduler, see Runner resources) |
| `--runner.cpus`, `GHA_SCALESET_RUNNER_CPUS`, ... | `--runner.resources.max.cpus`, `GHA_SCALESET_RUNNER_RESOURCES_MAX_CPUS`, ... |

Migrate a config file in place (keeps comments, writes
`<file>.bak-pre-0.11.0`) with `deploy/migrate-0.11.0.py <config.yaml>`
from the release, then check it with `gha-scaleset -config <file> -check`
before restarting. Flags/env in units or scripts need the renames by hand.
Defaults are unchanged (max 4 CPUs, 10240 MiB, 16384 pids) and no `min` is
set, so runners start exactly as before.

**0.6.0 / 0.6.1** renamed the "registry gateway" to **registry cache** and made the
disk image the default for `cap: hard` (use 0.6.1: in 0.6.0 the image was
mounted from the sandboxed unit's own mount namespace, invisible to the host,
and the storage subcommand ignored `-config`):

| Before | Now |
|---|---|
| config `gateway:`, `--gateway.*`, `GHA_SCALESET_GATEWAY_*` | `registryCache:`, `--registryCache.*`, `GHA_SCALESET_REGISTRYCACHE_*` (old names warn, accepted until 0.7.0) |
| `gha-scaleset gateway`, `gateway-config` | `gha-scaleset registry-cache`, `registry-cache-config` (old names still work) |
| unit/user `gha-gateway`, `/run/gha-gateway/` | `gha-registry-cache`, `/run/gha-registry-cache/` |
| `/srv/gha/cache` (plain dir) | `/srv/gha/registry-cache` on `/srv/gha/registry-cache.img` (ext4, size = `storage.limit`) |
| `gateway-storage.sh` (ExecStartPre) | `gha-registry-cache-storage.service` (`gha-scaleset registry-cache-storage`) |
| metrics `gha_scaleset_gateway_*`, segment `gateway` | `gha_scaleset_registry_cache_*`, segment `registry_cache` |
| runner env `GHA_GATEWAY_*`, label `...gateway-token` | `GHA_REGISTRY_CACHE_*`, `...registry-cache-token` (both set/read, so older runner images keep working) |

Migrate an existing host once with `sudo ./deploy/migrate-0.6.0.sh <config>` (0.6.1 release)
from the unpacked release (renames user/unit/dir, moves the existing cache into
the new image, restarts both services; prints rollback commands).

**0.5.0**: network + firewall moved into the daemon (drop `ExecStartPre`
`setup-network.sh` and the `GHA_*` unit env); `user:` for the unprivileged
daemon (install the binary outside `/home`).

## Security model (what this does and doesn't protect)

Protects against: jobs touching the host filesystem, the host Docker daemon (and
therefore other containers), host services/ports, other Docker networks, each other's
files and images, leftover state between jobs, unbounded CPU/RAM/PIDs.

Does not protect against: kernel exploits (shared kernel; VMs need KVM which this VPS
lacks), poisoning via the persistent volumes (see above), exfiltration of the job's own
secrets to the internet, abuse of outbound internet.

That holds for `sysbox-runc` runners. Profiles on `runc` or `host`
(only if the root lists them in `runner.allowedRuntimes`) keep the network,
device, `/sys` and resource protection and survive accidents like
`rm -rf /`, but a job is root without a user namespace there and can
deliberately reach the host: give them trusted repositories only, on their
own labels ([Runtimes](#runtimes-runnerruntime)).

The daemon itself has the host Docker socket (root-equivalent), the GitHub App key
and, if configured, the runner image's registry credentials (`runner.imageAuth`,
used for its own pull of the runner image only, never passed to a runner); it
never runs job code. The registry cache holds relayed job registry
credentials in memory (per runner, dropped when the runner is gone) and parses
input from every runner, so it runs as its own unprivileged, sandboxed user
without Docker access. A runner can only get cached content that the upstream
registry lets *it* read.
