# Docker logins and the registry cache: live check, bbb-invoices, 2026-11-11 (rfc GHA-021)

Workflow `.github/workflows/tools-gha-scaleset-logins.yaml`, private image
`ghcr.io/bigbadbyte/lib-devops/devops-tools:dev`, login with the job's
`GITHUB_TOKEN` (packages: read).

## Run 1: scratch scale set, test image built from f598fa1

All five jobs succeeded and every pull worked, but the registry cache refused
every scratch runner (`unknownRunner` +77): prod's daemon re-syncs the cache's
token set every 30 s and drops tokens it doesn't own (shared-ownership issue,
added to GHA-015). Pulls went to GHCR directly (correct fallback), so cache
hits weren't measurable there. dind didn't come up (TLS default; fixed in the
probe).

## Run 2: prod scale set bbb-ci, released gha-runner:0.15.1 (1f8e03a)

| Job | Probe | Result |
|---|---|---|
| host | runner Docker config plain (no credsStore/credHelpers) | ok |
| host | `docker login ghcr.io` stored plain, relayed by the watcher | ok |
| host | private pull, repeat pull after `rmi`, public pull | ok |
| mounted-config | `docker:29-cli` container with the runner's `~/.docker` mounted: `mysql:8.4` and private pull (**the reported failure**) | ok |
| container-job | `container: docker:29-cli`, login inside (`/github/home/.docker/config.json`), private pull | ok |
| credentials-field | `container:` private image via `credentials:` | ok (pulled directly, see below) |
| dind | `docker:29-dind` started by the job: login + private + public pull | ok (never uses the cache, by design) |

Registry cache counters for the run: manifest hits 1 -> 26, blob hits
0 -> 79, blob misses 0 -> 27, `unknownRunner` 0 -> 0, refused 0 -> 32.
All 32 refusals were at 18:02:36-39, i.e. the `credentials-field` job image
pull: the runner logs in with its own temporary config, which isn't relayed,
so the cache can't verify that runner for the private image and Docker pulls
it from GHCR directly. Documented in the README table.

## Unit / script tests

- `internal/runtime/registries_script_test.go` runs the real `gha-registries
  render`: fails on the pre-GHA-021 script (`credsStore: gha` written),
  passes now; a leftover `gha` credsStore is removed, a job's own settings kept.
- `cmd/docker-credential-gha/watch_test.go`: login, re-login, logout, file
  removal; runner and container-job configs.
