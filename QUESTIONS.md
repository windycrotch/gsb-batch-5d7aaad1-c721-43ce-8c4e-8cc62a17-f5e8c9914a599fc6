# QUESTIONS.md

Open questions from headless work (AGENTS.md §3). Each: question, related
RFC, blocking or not, the decision taken meanwhile, alternatives.

## GHA-016 — aligning gha-scaleset with AGENTS.md / DEVELOPMENT.md

### Q1. Where do gha-scaleset's invariants and commands live?
- **RFC:** [GHA-016](rfc/archive/GHA-016-agents-md-alignment.md)
- **Status:** answered by the supervisor: in `tools/gha-scaleset/PROJECT.md`, linked from the root `PROJECT.md` (AGENTS.md
  1.3.0 / DEVELOPMENT.md 1.1.0 keep the shared manuals generic and locked).
  The former component `DEVELOPMENT.md` was folded into it.
- **Open part (non-blocking):** only gha-scaleset has a `PROJECT.md` yet; the
  `BASE`, `BOOT` and `CT` components are marked "not yet" in the root map.

### Q2. Golangci-lint instead of the in-repo `cmd/sizecaps`?
- **RFC:** GHA-016
- **Blocking:** no
- **Decision:** a small stdlib checker (`cmd/sizecaps`, ~300 lines, tested).
  DEVELOPMENT.md §2.7 asks to justify every dependency, and golangci-lint's
  funlen/gocyclo/nestif don't cover struct fields, interface methods or file
  length the same way; the in-repo tool checks exactly the §2.6 table and has
  an exceptions file that fails when stale.
- **Alternatives:** golangci-lint with funlen, gocyclo, nestif, lll and a
  custom rule for fields/methods (more coverage of other smells, one more
  pinned tool in CI).

### Q3. Coverage floors below 80% for host-only code
- **RFC:** GHA-016
- **Blocking:** no
- **Decision:** `coverage-floors.txt` lists packages that can't reach 80%
  without a real host, each with a reason: `cmd/gha-scaleset` 75% (root setup,
  iptables, slices, privilege drop), `internal/diskimg` 70% (loop devices), and
  0% for the two manual diagnostic tools and the test fakes. Total is 85.7%.
  Floors only go up (an entry > 10 points below actual coverage fails).
- **Alternatives:** gated integration tests (`-tags integration`) on a
  disposable VM/container with root and Sysbox (DEVELOPMENT.md §3.1), counted
  into coverage; would let these floors rise to 80%. Proposed as a follow-up
  ticket if wanted.

### Q4. Golden and fuzz tests (DEVELOPMENT.md §3.1)
- **RFC:** GHA-016
- **Blocking:** no
- **Decision:** not added in this ticket. Equivalent checks exist where they
  matter: the committed JSON Schema is compared byte-for-byte in CI (a golden
  file), the refactor was verified with byte-identical `-h`, `-print-schema`,
  `-print-config` (13 CLI paths), `/metrics`, `/stats` and the iptables
  command sequence. Fuzz targets for the config parsers (YAML, env, flags,
  sizes, durations, `network.allow`) would be a good follow-up.
- **Alternatives:** add them now (scope creep for an alignment ticket).

### Q5. The old `runtime.Fake` import path
- **RFC:** GHA-016
- **Blocking:** no
- **Decision:** moved to `internal/testutil` without a forwarding alias in
  `internal/runtime` (internal package: no external users).
- **Alternatives:** keep a deprecated alias for one release (pointless for an
  internal package).

## GHA-032 — cloned volumes (headless 2026-11-19)

### Q8. `refresh.when.refs` / `protectedRef`: no trusted source for them
- **RFC:** [GHA-032](rfc/wip/GHA-032-cloned-volumes.md) "refresh.when"
- **Status:** **resolved 2026-11-20** (owner: "if the API thing would work - do it")
- **Finding:** the scale-set job messages carry no git ref and no protected
  flag; the job's own `GITHUB_REF` is untrusted.
- **Decision (owner):** read them from the REST API with the pool's own
  credentials when a job ends: `GET /repos/{o}/{r}/actions/runs/{run}`
  (`head_branch`, `event`, `head_repository`) and, for `protectedRef`,
  `GET /repos/{o}/{r}/branches/{b}`. Only for rules whose other fields
  already matched; a fork or PR run never matches a ref rule; a failed
  lookup never promotes (`reason="ref_lookup"`). Tag pushes give
  `refs/tags/<t>`. Permissions: GitHub App repository *Actions: Read* (+
  *Contents: Read* for `protectedRef`); PAT classic `repo`. Checked at
  start for every literal `repo` (the error names the permission);
  documented in README "Cloned volume: GitHub permissions", `-h`, schema,
  example 19.
- **Verified:** unit tests against a fake API (App token minting and
  caching, push/tag/fork/PR runs, 404 with `X-Accepted-GitHub-Permissions`);
  against the real API with the production App, which lacks the new
  permissions today: the start check fails with `... (App permission
  Actions: Read): ... (needs actions=read)`. **Not verified:** a successful
  lookup on real GitHub (needs the permission granted to the App, or a PAT;
  none is available headlessly).

### Q9. Where the clone pool may live
- **RFC:** GHA-032 `clone.uri`
- **Status:** **resolved 2026-11-20** (owner: "not intuitive - document it
  clearly")
- **Decision:** unchanged: `uri` must already be on the backend's
  filesystem; the daemon creates no filesystem, image or loop device. Now
  stated in the README (own section "Filesystem for the cloned volume",
  with btrfs and zfs setup), the schema, `-h` and example 19.
- **What we already loop-mount:** the registry cache with `storage.cap:
  hard` (`/srv/gha/registry-cache.img`, ext4, `/dev/loop0` on
  bbb-invoices), so its size limit is enforced by the filesystem. Measured
  2026-11-20 on bbb-invoices: big sequential writes 130 MB/s through a loop
  image without direct I/O (how `internal/diskimg` sets it up today), 263
  MB/s with direct I/O, 423 MB/s native ext4; extracting the `node:22`
  tree (27k files) plus sync was within noise of native (13-20 s either
  way). So the registry cache pays roughly 3x on big blob writes.
- **Follow-up (owner 2026-11-20: "do both"):** (1) direct I/O on every
  loop device diskimg sets up, switched online on an attached one
  ([GHA-034](rfc/backlog/GHA-034-loop-devices-direct-io.md)); (2) opt-in
  daemon-managed btrfs image for the clone pool
  (`source.clone.image.size`), since the hosts have no spare disk. Both
  implemented with unit tests; **not run live yet** (see Q11).

### Q10. btrfs simple quotas don't count a snapshot's shared bytes; zfs
- **RFC:** GHA-032 "Size limits"
- **Status:** **resolved 2026-11-20** (owner: "fine, as long as it works
  reliably and will continue to work for zfs")
- **Finding (btrfs):** with simple quotas a subvolume's qgroup only counts
  extents it wrote, so a promoted base reported 16 KiB for 4.2 GB.
- **Decision (btrfs):** base sizes from `btrfs filesystem du -s` (cached per
  generation); the growth quota stays a qgroup limit on exclusive bytes at
  `maxSize - base`.
- **zfs:** implemented as a second backend (`backend: zfs`) behind the same
  pool, so the accounting question doesn't arise there: `referenced` counts
  shared blocks, and `refquota` caps base + growth directly (the pool passes
  the whole `maxSize`). Found and fixed on a live pool (zfs 2.2.2, as the
  dropped daemon with `zfs allow` delegation):
  1. unprivileged `zfs create/clone/receive` exit 1 after creating the
     dataset ("may only be mounted by root"); treated as success, then
     `zfs mount` (CAP_SYS_ADMIN);
  2. a zfs clone depends on its origin, so a base made by cloning would
     pin the runner's clone forever; one `zfs promote` only lifts one level.
     A new base is now an independent copy (`zfs send | receive`, ~30 s for
     1.6 GB), made outside the pool lock;
  3. a replaced base that runners still use can't be destroyed: it is
     renamed to `retired-*` (unmounted) and destroyed once its last clone is
     gone;
  4. zfs leaves empty mountpoint dirs after destroy/rename, which made the
     pool see slots that didn't exist; removed (rmdir only).
  Shared pool changes from this (both backends): per-runner freeze names
  (`latest.new.<runner>`), and leftovers of an interrupted promotion are
  removed when the pool opens.
- **Verified:** the same live cycle on both backends (3 generations, a base
  swapped while a runner still uses the old one, rollback, the per-runner
  quota inside a Sysbox runner, a promotion killed mid-way): both end
  clean. zfs was installed temporarily on bbb-invoices for this (file-backed
  pool) and removed again.

### Q11. Where to run the live tests of the managed image and direct I/O
- **RFC:** [GHA-032](rfc/wip/GHA-032-cloned-volumes.md),
  [GHA-034](rfc/backlog/GHA-034-loop-devices-direct-io.md)
- **Status:** **resolved 2026-11-20** (owner: "bbb-invoices, scratch
  image"). Run and removed again; the production registry cache device
  was not touched (its direct I/O comes with the release). Results:
  `tools/gha-scaleset/docs/spikes/cloned-volumes-2026-11/`.

### Q12. RFC amendment GHA-033
- **RFC:** [GHA-033](rfc/archive/GHA-033-rfc-amendment-gha-032-cloned-volumes.md)
- **Status:** **resolved 2026-11-20**: every row decided by the owner in
  conversation (generic cloned volumes, volume-level flags, rollback by
  volume name, `result` aliases, the RFC metric names, configurable
  free-space levels with queuing, btrfs keeps simple quotas) and folded
  into GHA-032.
