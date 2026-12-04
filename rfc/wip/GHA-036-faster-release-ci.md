---
id: GHA-036
title: Faster gha-scaleset release CI (runner image build ~15 min, setup-go ~7 min)
state: WIP
owner: "dit-darius"
priority: medium
depends: []
created: 2026-11-21
found-in: owner, release 0.21.1 (2026-11-21): "build + push runner image took ~15 minutes, setup-go another 7"
---

# GHA-036 — Faster release CI

## Context

The release of 0.21.1 (`.github/workflows/release.yaml`,
one job on a gha-scaleset runner on bbb-invoices) took about 40 minutes.
The owner saw "build + push runner image" at ~15 min and `setup-go` at
~7 min. Both run inside an ephemeral runner, so nothing is cached between
runs. Not investigated yet; likely causes to check:

- **Runner image, multi-arch:** `docker/build-push-action` builds
  linux/amd64 and linux/arm64. The arm64 half runs under QEMU emulation
  (`apt-get install` of build-essential, python3, ... emulated, plus the Go
  build of docker-credential-gha cross-compiled, which is fine). No build
  cache: every release re-downloads the actions-runner base image and
  re-runs apt for both architectures.
- **setup-go:** the toolchain is downloaded per run (no tool cache in an
  ephemeral runner), then `actions/setup-go`'s module cache restore/save
  through the GitHub cache service; `go test -race` and `make dist-all`
  build three platforms.
- The same job also runs the full test suite, sizecaps and coverage; the PR
  workflow already ran them on the same commit.

## Baseline (measured 2026-11-21, release 0.21.2 run 44888848083, PR run 44888848036)

Release job (one job, runner gha-bbb-ci on bbb-invoices): **28.2 min**.

| step | time | what takes the time (from the step log) |
|---|---|---|
| setup-go | **349 s** | Go toolchain downloaded (10 s) and extracted (17 s), then *copied into the tool cache* `_tool/go` (**102 s**, which an ephemeral runner throws away); then the module/build cache restored from GitHub's cache service: 436 MB at **2.5 MB/s** (**162 s** + 53 s unpack) |
| test (vet, race) | 110 s | the same `make test` the PR workflow just ran on the same commit |
| size caps + coverage | 68 s | `make sizecaps cover`: the tests again, with coverage |
| setup-qemu + buildx | 60 s | |
| build + push runner image | **693 s** | no layer cache: both architectures pull the actions-runner base (~280 s each, in parallel); the apt layer takes **350 s on arm64** (QEMU emulation) vs 66 s on amd64 |
| build binaries | **347 s** | `make dist-all` depends on `test`: a **third** full test run, then 3 cross-compiles |
| tag + release | 10 s | |

PR workflow, same commit: `test` job 10.2 min (setup-go 350 s again, tests 113 s,
coverage 73 s), `image` job 15.1 min (the same image built again, 788 s, not pushed).

So of 28 min: ~6 min setup-go, ~11.5 min image build, ~8 min three test runs.

## Goal

A release in well under 15 minutes, without weakening what is checked.

## Ideas to measure (one at a time)

- Docker layer cache: `cache-from/cache-to type=registry` (a `:buildcache`
  tag on GHCR) or `type=gha`; or a persistent BuildKit on the host.
- arm64 natively (an arm64 runner) or in a separate parallel job, instead
  of QEMU in the same build.
- Split the Dockerfile so the slow apt layer rarely changes and stays cached.
- Go: a pre-installed toolchain in the runner image (`/opt/go`, the runner
  image is ours) or the shared volume as GOMODCACHE/GOCACHE; skip setup-go's
  cache save on the self-hosted runner.
- Don't repeat the PR workflow's tests in the release when the commit already
  passed them (or run them in parallel with the image build).
- Measure first: timings per step from a few release runs.

## Changes (round 1)

1. **One test run per job** (`make ci` = vet linux+darwin, sizecaps, `cover`
   which now runs with `-race`). Before: release ran the suite 3× (`test`,
   `cover`, `dist-all`→`test`), PR 2×. The release builds with the new
   `make binaries` (no tests); `make dist-all` still runs tests for humans.
   Nothing is dropped: the same vet, race, coverage, sizecaps and schema checks
   run, once each. The release still tests (it doesn't trust the PR run).
2. **Go without setup-go** (`.github/actions/go-env`): when the runner has the
   shared host cache (`volumes.shared`, `/cache` on bbb-ci, writable), Go
   comes from `/cache/go/sdk/<version>` (downloaded once by the first job,
   unpacked in a temp dir and renamed, so concurrent jobs are safe), and
   `GOCACHE`/`GOMODCACHE` live on `/cache/go` across ephemeral runners;
   `GOTOOLCHAIN=local`. A runner image that already has the go.mod version on
   PATH is used directly. Without the shared cache: `actions/setup-go` as
   before. (Go in the runner image was considered and not done: +~250 MB per
   image and every job, and a go.mod bump would need a runner image release
   first.)
3. **Runner image layer cache** in GHCR (`gha-runner:buildcache`,
   `mode=max`): every image build reads it; the release, main pushes and
   manual runs of the PR workflow write it (pull requests only read). Unchanged layers, the base image and the
   arm64 apt layer, are reused. Base images are pulled through the host's
   registry cache when the runner has `/etc/gha-scaleset/buildkitd.toml`.

## After (round 1, branch ci/faster-release, PR workflow dispatched)

| job | before | cold (first run) | warm |
|---|---|---|---|
| PR `test` | 10.2 min (setup-go 350 s, 2 test runs) | 19.2 min (run 44892700767: Go + module/build cache filled into `/cache` while testing) | **1.7 min** (run 44896623798: go-env 0 s, `make ci` 72 s, build+cross 14 s) |
| PR `image` | 15.1 min (build 788 s) | 12.9 min (run 44895585712: no cache yet, writes it) | **3.3 min** (run 44896623798: build 111 s from `gha-runner:buildcache`) |

The release job runs the same steps (go-env, `make ci`, schema, image build
with the same cache, `make binaries`, tag): expected about **5–6 min** warm vs
28.2 min. Not measured yet: no VERSION bump only to time CI; the next real
release records it here.

Shared cache on bbb-ci after the runs: `/srv/gha-cache/go` = build 1.4 GB,
mod 284 MB, sdk 283 MB. Go trims its build cache itself (entries unused for
5 days); a go.mod bump adds one more sdk directory (old ones can be deleted).

## Acceptance criteria

- [x] Per-step timings of the current release recorded (baseline).
- [x] Changes applied with before/after timings; no check dropped silently
      (PR workflow measured; release pending the next VERSION bump).
- [ ] Release total and the two slow steps documented.

## Completion
- Commit/PR:
- Date:
- Notes:
