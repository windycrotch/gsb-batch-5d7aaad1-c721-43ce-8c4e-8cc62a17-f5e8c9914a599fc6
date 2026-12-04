---
id: GHA-016
title: Align gha-scaleset with AGENTS.md / DEVELOPMENT.md (size caps, coverage floor, CI gates, layout, docs)
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-11-11
found-in: supervisor request - make gha-scaleset follow the repo's AGENTS.md (headless)
---

# GHA-016 — gha-scaleset vs AGENTS.md / DEVELOPMENT.md

## Context

AGENTS.md + DEVELOPMENT.md define merge-blocking rules (DEVELOPMENT §0, §7):
SOLID/Open-Closed via registries, ports-and-adapters, hard size caps (§2.6),
a coverage floor of 80% as a CI gate (§3.2, core >= 90%), fakes in a
dedicated test-util package, docs and examples in lockstep, per-project
invariants (AGENTS §4) and commands (AGENTS §5).

Audit of gha-scaleset 0.11.3 (`go run ./cmd/sizecaps cmd internal`,
`go test -coverprofile`):

| Rule | State before |
|---|---|
| Coverage floor 80% (CI gate) | total 69.6%; below: cmd/gha-scaleset 32%, driver/github 16%, runtime 17%, diskimg 35%, privdrop 50%. No coverage gate in CI. |
| Size caps §2.6 | 92 findings: 46 complexity > 12, 23 functions > 60 lines (worst: main 207, buildOptions 361, runRegistryCache 145), 4 files > 600 lines (scaler.go 980), 7 structs > 15 fields, 7 functions > 5 params, 4 nesting > 4, 1 interface > 6 methods. No cap check in CI. |
| Fakes in a test-util package | `runtime.Fake` lives in `internal/runtime` (production package); scaler test fakes in `_test.go` files. |
| Open/Closed | CI drivers already a registry (`ci.Register`); runtime is one adapter behind `runtime.Runtime`; config option table is data-driven. OK in principle. |
| CI gates | gofmt, vet (linux+darwin), race tests, schema up to date, cross build, shellcheck. Missing: coverage gate, size caps. |
| Docs | README is current (checked in 0.11.2); no per-project invariants/commands section as AGENTS §4/§5 ask. |

## Goal

Every rule above holds for gha-scaleset and is enforced in CI, so it can't
regress.

## Scope

1. **Size-cap checker** `cmd/sizecaps` (stdlib go/ast, no new dependency):
   function lines, params, complexity, nesting, struct fields, interface
   methods, file lines; exceptions file with mandatory reason; stale
   exceptions fail. Run in CI (`make sizecaps`).
2. **Fix the findings** by splitting (extract functions, sub-structs,
   option structs, file splits). Exceptions only where splitting harms
   clarity and the reason says why (e.g. the declarative option table).
3. **Coverage gate** `make cover` (total >= 80%, per-package floors in a
   file; packages that are thin wiring or need a real host are listed with
   a reason). Raise the low packages with tests behind fakes.
4. **Test-util package** `internal/testutil` for shared fakes (runtime
   fake moves there; `internal/runtime` keeps no test code).
5. **Docs**: gha-scaleset section with domain invariants (AGENTS §4) and the
   gate commands (AGENTS §5), in `tools/gha-scaleset/DEVELOPMENT.md`
   (component-level, generic files stay generic). README links it.
6. `CLAUDE.md` symlink at the repo root (AGENTS.md says it exists; it
   doesn't).

## Design notes

- Behaviour must not change: every refactor commit passes the full suite,
  and the size-cap/coverage numbers are re-measured per step.
- Golden/integration tests: out of scope here (separate tickets if wanted);
  noted in QUESTIONS.md.

## Acceptance criteria

- [x] `make sizecaps` passes with an exceptions file where every entry has a reason; in CI.
- [x] `make cover` passes (total >= 80%, per-package floors); in CI.
- [x] Shared fakes in `internal/testutil`.
- [x] `tools/gha-scaleset/DEVELOPMENT.md` with invariants + commands; README link.
- [x] `CLAUDE.md` symlink.
- [x] Full gate green; CI green on the push; prod unaffected (no behaviour change).

## Completion
- Commit/PR: 093cb17 .. 9a0da8f (12 commits), release 0.12.0.
- Date: 2026-11-11
- Notes:
  - Size caps: 92 findings -> 0 (one reviewed exception: cmd/volprobe main, a
    manual linear diagnostic). Largest file now 556 lines (was 980).
  - Coverage: total 69.6% -> 85.7%; driver/github 15 -> 100%, runtime 16 ->
    92%, privdrop 50 -> 98%, cmd/gha-scaleset 32 -> 78%, diskimg 38 -> 73%.
    Lower floors with reasons in coverage-floors.txt (host-only code).
  - CI: `make sizecaps` and `make cover` in the PR and release workflows;
    ran green on bbb-invoices for d718c16 (test, image, release, version).
  - No behaviour change, verified by comparing before/after: -h,
    -print-schema and 13 CLI paths (output + exit code), /metrics exposition,
    registry cache /stats JSON, the iptables command sequence (incl. injected
    failures), and the root-only cache storage path live on bbb-invoices
    (create with legacy migration, keep, grow).
  - Production seams added for tests (all default to the real thing): scaleset
    HTTP options, docker client opts, DNS/cgroup/proc paths, privdrop syscalls,
    a narrow dockerChecks interface. Listed in each package's doc comments.
  - Decisions taken headlessly: QUESTIONS.md (component DEVELOPMENT.md instead
    of filling the generic root files; in-repo checkers instead of
    golangci-lint; floors for host-only code; golden/fuzz as follow-ups).
  - Follow-ups (not done here): gated integration tests on a disposable root
    VM to lift the host-only floors (QUESTIONS Q3); fuzz targets for the config
    parsers (Q4).
