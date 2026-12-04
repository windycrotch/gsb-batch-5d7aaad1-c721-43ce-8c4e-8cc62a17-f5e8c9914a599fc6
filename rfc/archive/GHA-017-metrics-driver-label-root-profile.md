---
id: GHA-017
title: Metrics - driver label on every per-profile series; the root profile is "root" in metrics
state: DONE
owner: "dit-darius"
priority: medium
depends: [GHA-013]
created: 2026-11-11
found-in: operator request - tell CI drivers apart in metrics; "default" is a confusing name for the root runner config
---

# GHA-017 — `driver` label, root profile named `root` in metrics

## Context

- A daemon serves several profiles (runner configs: the root and `aux.<name>`),
  each with its own `driver` (today only `github`; GHA-002 adds more). The
  driver is only in the logs (`profile=… driver=…`), not in any metric.
- Every per-profile series carries `profile` (the runner config) and
  `scale_set`. The root runner config is labelled `profile="default"`, which
  reads like "unconfigured" in dashboards; operators call it the root config.
- `runner` is already a label: the runner **container** name (GHA-008). The
  runner config stays `profile`.

## Goal

Every series that carries `profile` also carries `driver`, and the root
runner config is `profile="root"` in metrics.

## Scope

In:
- `driver` label on: all `core` per-profile series (`gha_scaleset_runners`,
  `desired_runners`, `min/max_runners`, `listener_up`, `*_total` counters,
  job/prep/admission histograms), `runners` segment (`gha_scaleset_runner_*`,
  `runner_container_*`, `runner_job_info`, `job_*`, `job_container_*`) and
  `per_run` (`run_job_*`).
- Root profile = `profile="root"` in metrics only. Config (`aux` names,
  `-profile default`), container labels (`io.bbb.gha-scaleset.profile`,
  owner key `default/<scale set>`), state files and logs are unchanged, so
  adoption across the upgrade is unaffected.
- `root` becomes a reserved aux profile name (it would collide in metrics);
  schema + loader reject it.
- Per-run state (`per-run-metrics.json`) written by an older version has the
  old label set: such observations are dropped at load/scrape (one log line),
  never exported with shifted labels.

Out: an info metric (`driver` as a label is what was asked); renaming the
`profile` label.

## Design notes

- `metrics.ProfileID{Profile, ScaleSet, Driver}` is the identity passed to
  `Recorder.Profile`, `RunnerSource.Profile` and `RunnerCollector.Finish`
  (one value instead of growing positional strings).
- The metrics name is decided by config: `config.Profile.MetricsName()`
  (`"root"` for the root, else the aux name). The metrics package stays
  agnostic of config.
- Label order in descriptors: `profile, scale_set, driver, …` (exposition
  sorts labels anyway).

## Acceptance criteria

- [x] `driver` on every series that has `profile` (tests per segment: core
      `metrics_test`, runners/job `runners_test`, per-run `perrun_test`, scaler).
- [x] Root profile exported as `profile="root"`; aux profiles by name
      (`TestMetricsID`, `TestMetricsName`).
- [x] `aux.root` rejected by the loader and the schema (`TestBadProfileNames`,
      `TestSchemaRejectsBadDocs`).
- [x] Old per-run state with the old label set: dropped, no panic, logged
      (`TestPerRunDropsOldLabelSet`).
- [x] README (Metrics label table, Upgrading 0.13.0); VERSION 0.13.0;
      PROJECT.md invariants unchanged.
- [x] `make gate` green (total coverage 85.7%, metrics 88.8%).

## Validation

`make gate`; scrape a local daemon (`-check` doesn't serve metrics) or the
unit tests' `/metrics` output.

## Completion
- Commit/PR: gha-scaleset 0.13.0 (this commit)
- Date: 2026-11-11
- Notes: `docs/spikes/*/probe.sh` still strip `profile="default"` from their
  printouts; they are records of past live checks (their results files match
  0.12) and are left as they are.
