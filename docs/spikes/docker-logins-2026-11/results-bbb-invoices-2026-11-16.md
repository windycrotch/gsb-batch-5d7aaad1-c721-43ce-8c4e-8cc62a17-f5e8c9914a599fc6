# GHA-030 — `credentials:` login relay, live results (bbb-invoices, 2026-11-16)

Scope: relay the actions runner's temporary `container:`/`services:`
`credentials:` Docker config to the registry cache so private job/service
images are pulled **through the cache**, with the same per-runner upstream
verification as other logins.

## Discovery (actions-runner v2.338.1 source)

`ContainerOperationProvider.ContainerRegistryLogin` creates
`_work/_temp/.docker_<GUID>`, does `docker --config <dir> login`, pulls with
the same `--config`, then deletes the directory after the pull. The watcher
globs `_work/_temp/.docker_*/config.json`.

## Implementation (0.18.0 → 0.18.5)

- Glob relay for the temporary configs, plus `CredsGrace` in the cache: an
  anonymous 401/403 on a private manifest waits (default 10 s) for relayed
  credentials and retries with them.
- Root watcher with `HOME=/home/runner`: job containers write their Docker
  configs as root (0600), unreadable by the runner user.
- One **union of all watched configs** (runner config, job-home config,
  temporary configs): a config's logout drops a registry's credentials only
  when no other watched config provides them.

Root causes found by live debugging (instrumented cache + manual watchers in
sandboxes): (1) EACCES on the root-written job-home config; (2) deletion
races — the job image's temp-config logout wiping the service image's or the
job-home's fresh login for the same registry. The intermittency of the
failures came from tick alignment and relay timing, not from the
verification mechanism.

## Verification (probe `tools-gha-scaleset-logins.yaml`, prod scale set bbb-ci)

Three consecutive runs on 0.18.5 (all jobs: host, mounted-config,
container-job, credentials-field incl. a private `services:` image, dind):

| Run | FAILs (probe checks) | Cache refusals | Grace saves |
|---|---|---|---|
| 1 (v) | 0 | 0 | 1 |
| 2 (w) | 0 | 0 | 0 |
| 3 (x) | 0 | 0 | 0 |

- `credentials-field` (private `container:` and `services:` images via
  `credentials:`): both images authorized through the cache (`anon=false`),
  zero refusals for `bigbadbyte/lib-devops/devops-tools`.
- The one anonymous private manifest in run 1 was authorized after
  credentials arrived (the grace doing its job).
- All previously covered login paths still pass (no regressions).
- Repeat pulls are served from cache (`host:pull-private-again ok`).

The older `results-bbb-invoices-2026-11-11.md` attribution of all 32
refusals to `credentials-field` was imprecise: the container-job's private
pull (root-written job-home config) accounted for most refusals.
