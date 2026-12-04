> **FIRST: read [AGENTS.md](AGENTS.md) in full and comply with it before
> anything else** (also after a context compaction or summary; AGENTS.md §0).

# PROGRESS.md — rolling work handoff

Updated: 2026-12-05

## 2026-12-05 — recycling-chain contract tests (evaluation task 68438 / run-A)

Task: make "the container is really gone" the only trusted basis for releasing
a runner's global budget slot, shared ledger share and `Lifecycle.Gone`;
failure backoff grows with consecutive failures and caps at 5m; one delete
attempt per runner in flight; pending runners still count toward target (no
replacement); shutdown either finishes bounded deletion or keeps the runner
pending with no mixed state; released slots are re-claimable by other profile
tiers; add tests for normal reclaim, consecutive retries, concurrent attempts
and shutdown finalization.

- The chain already implemented the GHA-005 contract in
  `internal/scaler/retire.go` (retire only releases after `Remove` succeeds;
  `retiring` single-flight guard; `pending` + `Tick` retry; backoff capped at
  5m; `Shutdown` retains failures for Adopt). Change here is minimal and
  behavior-preserving: the inline shift/cap formula is extracted to the pure,
  fully-tested `removeRetryBackoff(base, failures)` in
  `internal/scaler/backoff.go` (same 10s-default doubling, same 5m cap).
- New `internal/scaler/reclaim_test.go` (package scaler, `rc`-prefixed fakes):
  7 tests — backoff sequence/cap table; normal job-completed reclaim with
  exactly-once budget/ledger/Gone; 10 deterministic clock-driven failures
  (schedule + cap wiring, capacity held, demand hammer blocks replacement,
  recovery releases once and warm-min refills); 12 competing retire callers
  + Tick hammer with a gated Remove asserting max concurrency 1 and resources
  held in flight; graceful shutdown releases and a second profile sharing
  Budget+Ledger re-claims the slot; failed shutdown retains pending state and
  a fresh scaler Adopts/cleans the leftover; slow Remove bounded by
  RemoveTimeout leaves the runner pending.
- Verification (Linux; the Windows native toolchain cannot build the
  Unix-only `internal/resources` import graph — run tests in WSL
  Ubuntu-24.04): `gofmt -l internal/scaler` clean, `go vet ./internal/scaler/...`,
  `go test -race -count=1 ./internal/scaler/...` green; new tests pass
  `-count=10/20` under `-race`; whole scaler package `-count=5 -shuffle=on`
  green; `go run ./cmd/sizecaps internal/scaler` exit 0; `removeRetryBackoff`
  coverage 100%, `retire` 97.4%.
- Snapshot note: this evaluation snapshot is pruned to `internal/scaler` —
  `internal/config` (missing `config.go`/`Duration`/`Config` definitions;
  `internal/brand` TestNoOldNamesOutsideCompat flags the missing compat entry)
  and `cmd/runbox` do not build on either OS at baseline; scaler itself is
  self-contained (it does not import internal/config). Module downloads used
  `GOPROXY=https://goproxy.cn,direct` (proxy.golang.org unreachable);
  go.mod/go.sum churn from downloads was reverted.

## Current focus: open-source release and 1.0.0 (GA)

runbox moved out of the `bigbadbyte/lib-devops` monorepo on 2026-12-01
(it was `tools/gha-scaleset`; history kept, see PROJECT.md "History"). Last
release there: **gha-scaleset 0.23.0** (capacity advertising, GHA-041).
Next release from this repository: **1.0.0**, then GA.

Before the repository is made public:

1. **History cleaned (done 2026-12-01, owner's decisions).** All history
   was rewritten with git filter-repo: the GitHub App client/installation/App
   ids became placeholders (`Iv23liEXAMPLEclient1`, `12345678`, `123456`);
   provider and host names (`hoster-a`, `hoster-b`, `ci-host-N`, `node-aN`,
   `ci-rack-N`, `monitoring.example.com`); public IPs became documentation
   ranges (192.0.2.x, 198.51.100.x, 2001:db8::). A 20 MB binary committed by
   mistake (`gha-scaleset`, Nov 11) was dropped. Kept by decision:
   `bbb-invoices` (host name only), people's names / GitHub handles,
   `bigbadbyte` and `unusnullus` org names. Rescan: none of the old values in
   any blob or commit message; gitleaks: only the 2 placeholder PEMs. Backup
   of the pre-rewrite repo: `/tmp/opencode/runbox-pre-furnace-*.bundle`.
   Only `gha-scaleset-v*` tags were kept (the lib-devops chart/devops tags
   pointed at unrelated history).
2. **runbox 1.0.0 released (2026-12-02).** Tag `v1.0.0` (`fcd6468`), GitHub
   release with binaries (linux amd64/arm64, darwin arm64), schema, deploy
   tarball and SHA256SUMS (checked); runner image
   `ghcr.io/bigbadbyte/runbox/gha-runner:1.0.0` (+ `latest`, multi-arch,
   manifest list `sha256:a943cd93…`). Built and released by this repo's own
   CI on bbb-invoices (`RUNS_ON=bbb-ci`). RBX-001 and RBX-002 archived.
   bbb-invoices runs 1.0.0 (locally built, same commit) with the locally
   loaded runner image of that commit; switching it to the GHCR image needs
   the host to log in to GHCR for `bigbadbyte/runbox` (its docker config has
   no ghcr.io credentials; `docker manifest inspect` → unauthorized).
3. **Repository:** `bigbadbyte/runbox`, private. Branch `main` = this
   lineage; `claude/import` (the default branch) = the other session's
   hub/engine rewrite (GHA-023), unrelated history. Decide which becomes
   `main` / default before publishing.

Working rules learned the hard way (2026-12-01): no privileged containers,
host cgroup namespace or systemd-as-init on the owner's laptop (it killed
the X session); never send SIGQUIT to a live daemon to get a stack (it
exits; restarted by systemd).
3. **GHA-023** (split into a CI-neutral hub + CI adapters) is being done by
   the owner in another session on another server; it comes here for review.
   Do not start it here.
4. **CI (done):** jobs run on `vars.RUNS_ON` (a self-hosted label) or
   `ubuntu-latest`; PRs from forks always run on `ubuntu-latest`. Still to do
   on GitHub: set `RUNS_ON`, turn on "Require approval for all outside
   collaborators".
5. Publish: create `github.com/bigbadbyte/runbox`, push (main + the
   `gha-scaleset-v*` tags), enable GHCR for `ghcr.io/bigbadbyte/runbox/gha-runner`.
   lib-devops removal: its REPO-001 (committed there locally, not pushed).

## Open RFCs (carried over)

- wip: GHA-032 (cloned volumes; live run on a scratch profile open),
  GHA-035, GHA-036 (faster release CI; time a real release), GHA-037,
  GHA-039 (repo volume on the clone pool; draft, never committed before the
  move).
- backlog: GHA-001, 002, 003, 014, 015, 019, 023, 024, 025, 027, 031, 034,
  040 (a cloned volume with no base gives runners a root-owned dir).
- Known, no ticket yet: a job's leftovers in a cloned `work` base reach every
  later runner on that host (the base refreshes from any matching job; narrow
  `refresh.when` per workflow or ref).

## Deployments (not managed from this repository)

The hosts running it are the owner's and Marius's; this file keeps no host
addresses. Last known: bbb-invoices on 0.21.1; the CI-HOSTS hosts on 0.22.0
(shared production tiers since 2026-11-27); 0.23.0 deployed nowhere.
