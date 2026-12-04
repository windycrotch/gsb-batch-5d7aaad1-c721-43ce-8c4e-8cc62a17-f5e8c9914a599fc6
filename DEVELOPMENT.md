---
version: 1.1.0
revised: 2026-11-11
author: netikras
---

# DEVELOPMENT.md — How we build this project

This is the engineering handbook for this project. It defines the architecture,
the coding and testing discipline, and the workflow every contributor — human or
agent — must follow.

> **Reusable across repos.** This handbook contains shared engineering rules.
> Keep project-specific descriptions, invariants, repository layout, roadmap,
> release details, and exact commands in [PROJECT.md](PROJECT.md). The examples
> here are illustrative; follow the project sources and commands documented there.

> **Read these first, in order:**
> 1. README.md — project overview.
> 2. [PROJECT.md](PROJECT.md) — project-specific context and specification map; create it
>    from verified sources if absent.
> 3. The applicable accepted RFC/ticket — product requirements and acceptance.
> 4. This file (DEVELOPMENT.md) — shared engineering rules.
> 5. rfc/README.md and PROGRESS.md — ticket workflow and current handoff.
>
> When this file and an accepted RFC disagree on product behaviour, the RFC
> wins. When they disagree on process, this file wins. Report conflicts with
> code or CI; never silently amend a specification.

---

## 0. Prime directives (read twice)

These five are **not aspirational** — they are merge-blocking acceptance
criteria for every single change. A PR that ships a feature but breaks one of
these is *not done* and must not be merged. Full detail follows in §2 and §3;
this is the short, loud version.

1. **SOLID, always.** Every type has one reason to change; every extension point
   is an interface; we depend on abstractions, not concretions. If you cannot
   name which SOLID principle a new type serves, stop and redesign. See §2.2.
2. **Design-pattern-driven extensibility, everywhere.** This codebase *will* be
   extended, overridden, and swapped at many layers — new behaviours, strategies,
   formats, transports, adapters, **and potentially whole new backends or
   platforms**. Build those seams with explicit, named patterns (Strategy,
   Registry/Factory, Decorator, Adapter, Facade, Template Method, Observer, …)
   inside a **ports-and-adapters** core. Adding a variant — including a new
   backend — must mean *adding an adapter package + registering it*, **never
   editing core logic or a central switch**. See §2.3 and §2.4.
3. **Clean code, capped size.** Small, single-purpose, well-named units. The hard
   size caps in §2.6 are enforced, not suggested. Big files/structs/functions are
   a design failure, not a formatting nit.
4. **Meet the coverage floor, TDD first.** The coverage floor (default **≥ 80%**)
   is the **floor**, enforced in CI as a hard gate (§3.2). Core logic packages are
   expected far higher. Write the failing test before the code. Coverage below the
   floor fails the build the same way a compile error does.
5. **Docs move with code.** The `.md` for a feature changes in the same commit as
   the feature (§6).

> Bring the discipline. Program to interfaces, favour composition, use the
> Gang-of-Four patterns where they fit, and keep structs small and cohesive. Each
> language has its own spelling for these ideas, but the design intent is
> universal — §2.3 maps the patterns to a concrete form so a team stays idiomatic
> *and* disciplined.

---

## 1. What we are building (one screen)

The project-specific system overview, components, and data/control flow belong
in [PROJECT.md](PROJECT.md). Keep this handbook generic.

## 2. Architecture principles

### 2.1 The non-negotiable invariants

Document project-specific correctness invariants in [PROJECT.md](PROJECT.md), each linked to
the accepted RFC that defines it. Keep this section generic; do not copy project
requirements here.

### 2.2 SOLID, applied to this codebase (mandatory)

SOLID is the first thing a reviewer checks. Each principle below has a concrete
"what this means here" and a "you are violating it if…" test.

- **S — Single Responsibility.** Each package in the layout (§4) owns exactly one
  concern (e.g. one package reads/sources, one schedules, one transforms, one
  presents, one mutates, one persists). Same at the type level: a struct has one
  reason to change. No `util`/`misc`/`common` dumping ground.
  *Violating it if:* a type both parses and renders; a function both decides and
  performs I/O; you reach for a "misc"/"helpers"/"common" package.
- **O — Open/Closed.** Growth happens by *adding a type and registering it*, never
  by editing a `switch`/`if-else` ladder over a kind. A new behaviour, format,
  column, transport, or backend = one interface implementation + one registry
  entry, touching **zero** existing core logic.
  *Violating it if:* supporting a new variant means editing a central switch, or a
  core package imports a concrete variant.
- **L — Liskov Substitution.** Every implementation is fully substitutable behind
  its interface — including the fakes in the test-util package, which must honour
  the same contract (same error/availability semantics) as production types. A
  test passing against the fake but failing against the real type means the
  contract is under-specified — fix the contract.
- **I — Interface Segregation.** Interfaces stay small and role-specific. No "fat"
  interface that forces implementers to stub methods they don't use. Clients
  depend on the narrow client-facing interfaces, never on concrete internal
  packages.
- **D — Dependency Inversion.** High-level policy depends only on abstractions.
  The clock, the environment (filesystem/OS/network), and any transport all sit
  behind interfaces defined by the *consumer* and injected in. Alternate
  implementations (e.g. in-process vs. over-IPC) implement the *same* interfaces.
  *Violating it if:* a business-logic package imports the OS/syscall/transport
  layer directly.

**Dependency direction rule:** dependencies point inward toward the domain
model/policy. The core model imports nothing project-external. Renderers,
transports, and environment adapters are the outermost ring and may be swapped
without touching the core.

### 2.3 Design patterns we use deliberately (pattern → concrete form)

This codebase is explicitly built to be extended and overridden at many layers.
Use these named patterns for those seams; a reviewer may ask "which pattern is
this seam?" and "how do I add a variant without editing existing code?".

| Need / seam | Pattern | Typical form |
|---|---|---|
| Swap algorithm/behaviour behind a stable contract | **Strategy** | a small interface per role, many implementations |
| Discover/construct variants by id without a switch | **Registry + Factory** | id-keyed registries populated at startup/init |
| Enrich an entity without subclassing | **Decorator** | a chain of decorators over the entity |
| Uniform API over format differences | **Adapter** | per-format decoder → one canonical DTO |
| Hide subsystem complexity from clients | **Facade** | a client/app-orchestration facade package |
| Fixed pipeline skeleton, pluggable steps | **Template Method / Pipeline** | the core pipeline stages (§1) with pluggable steps |
| Notify subscribers of new state | **Observer / Pub-Sub** | a subscription/event stream |
| Configurable construction without telescoping ctors | **Functional options** | `New(...Option)` constructors |
| One behaviour, many concrete kinds | **Interpreter / Visitor** | expression/AST evaluation and type-checking |
| Encapsulate a mutation as a reversible unit | **Command + Memento** | plan/apply/restore with captured original state |

Guidance: **program to interfaces, favour composition over inheritance**, and
prefer a small interface + many implementations over one type with mode flags. Do
not add a pattern where a plain function suffices; do not hand-roll a switch where
a Registry seam already exists.

### 2.4 Extensibility & portability are global requirements

Extensibility is not a per-feature nicety here — it is the **default posture of
the whole codebase**, expressed as a **ports-and-adapters (hexagonal)**
architecture.

```text
                 ┌─────────────────────────────────────────────┐
   adapters →    │  ENVIRONMENT-AGNOSTIC CORE                   │   ← adapters
 (outer ring)    │  model · policy · pipeline · config          │  (outer ring)
                 │  semantics · registries · state logic        │
  data sources   │                                             │  renderers
  platform APIs  │  defines PORTS (interfaces), depends on      │  serializers
  storage        │  nothing environment-specific               │  format decoders
  transports     └─────────────────────────────────────────────┘  transports
```

**The core is environment-agnostic and never imports environment-specific
packages.** Nothing in the model, policy, pipeline, config *semantics*, or the
registries may import an OS/syscall/transport package, assume a specific
filesystem layout, or reference a platform concept. All such specifics live
behind **ports** — interfaces owned by the core — implemented by **adapter
packages** in the outer ring.

Representative ports (names illustrative, contracts normative):

```text
Source          enumerate + read normalized entities for this environment
CapabilityProbe report what this platform/build/privilege level supports
Effector        perform the domain's mutating actions per platform
Clock, Transport, Renderer, Decoder, Collector, Resolver, ...
```

Rules that make new backends *additive, not invasive*:

1. **The first shipped platform is an adapter, not a baked-in assumption.** Any
   "supported platform X only" line in the RFC is a **shipping-scope** decision
   (what we release now), *not* an architectural one. Adding another platform
   later must be a new adapter package implementing the same ports — **zero
   changes to the core**. If a real conflict with RFC scope surfaces, raise an
   amendment ticket; do not smear platform specifics into the core.
2. **Isolate environment specifics** behind build-tagged files and/or separate
   adapter packages, selected by a factory/registry at startup. Shared behaviour
   stays in tag-free files.
3. **Same global pattern for every extension axis**, not just platforms:
   behaviours, sources, resolvers, effectors, renderers, output formats, config
   formats, transports, and any other variable kind. Each is a **port + a
   registry**; adding support = writing an adapter and registering it.
4. **Graceful degradation is built in.** The capability model + "unknown ≠ zero"
   (§2.1) means a port with no adapter on the current platform reports
   `unsupported`, and platform-specific concepts become optional, capability-gated
   attributes that render unavailable elsewhere — never fabricated.
5. **Keep the vocabulary neutral.** Prefer environment-neutral names in the core
   model; where a concept is intrinsically platform-specific, model it as an
   optional, capability-gated attribute behind a port rather than a mandatory
   field.

*You are violating this section if:* a core package imports the OS/syscall layer
or hardcodes a platform path; a new capability requires editing a switch in the
core; or supporting a second platform would require touching anything but new
adapter packages and their registration.

### 2.5 Clean-code rules we actually enforce

- Prefer composition over inheritance; decorate entities via decorator chains.
- Functions do one thing; keep cyclomatic complexity low; extract parsers.
- Names describe intent; exported identifiers have doc comments.
- Errors are wrapped with context; expected outcomes (e.g. a resource vanished
  under us) are not errors to log per-occurrence.
- No global mutable state except registries populated at startup and never
  mutated afterward.
- No direct clock / filesystem / OS / syscall access in business logic — go
  through the injected clock / source / effector (enables TDD and determinism,
  and satisfies DIP).
- Concurrency: prefer immutable snapshots; share by communicating; everything
  concurrent is exercised under the race/thread sanitizer.

### 2.6 Size caps (hard limits, enforced in review)

Small units are how SOLID stays real. These are **caps, not targets** — most code
should be well under them. Exceeding a cap is a signal to split, and requires an
explicit, justified note in the PR *and* reviewer sign-off.

| Unit | Soft target | **Hard cap** |
|---|---|---|
| Function / method body | ≤ 40 lines | **60 lines** |
| Function parameters | ≤ 4 | **5** (beyond → options struct) |
| Cyclomatic complexity / function | ≤ 8 | **12** |
| Struct fields | ≤ 10 | **15** (beyond → compose sub-structs) |
| Interface methods | ≤ 4 | **6** (beyond → segregate, see ISP) |
| Source file | ≤ 400 lines | **600 lines** |
| Nesting depth | ≤ 3 | **4** (use early returns/guard clauses) |
| Package exported surface | keep minimal | review if it sprawls |

If a unit wants to exceed a cap, the correct move is almost always to extract a
type or function — which usually surfaces a missing abstraction anyway. Enforce
these with your linters in CI (e.g. function-length, cyclomatic-complexity,
cognitive-complexity, nesting, and line-length checks).

### 2.7 Dependency policy

Add dependencies conservatively. Each new module dependency must be justified in
the PR/ticket ("why not the standard library?"). Prefer the standard library for
parsing, concurrency, and I/O. If one large dependency is unavoidable (e.g. a UI
framework), choose it deliberately and record the rationale in a ticket.

---

## 3. Test discipline (TDD first)

We practise **test-driven development**: red → green → refactor. Write the
failing test that expresses the acceptance criterion, make it pass minimally,
then refactor with the test as a safety net. The early test seams (fake clock,
fake source, fake effector, fake state) exist specifically so TDD is possible
from the first unit.

### 3.1 Test categories

| Category | Purpose | Runs in CI |
|---|---|---|
| **Unit** | Logic in isolation using fakes. The default. | always |
| **Property/Fuzz** | Parsers/decoders never panic; invariants hold (e.g. transforms preserve the identity set; short-circuit respected). | fuzz smoke always; longer fuzz on demand |
| **Integration** | Real environment, real I/O, spawned helper processes in a disposable sandbox/container. Never against arbitrary shared resources. | gated (build tag / label) |
| **Golden** | Stable output: rendered tables/trees, serialized schema v1, capability reports, effective-config dumps. Normalize volatile fields (timestamps, ids, colors). | always |
| **Perf/Bench** | Synthetic fixtures at representative scales; enforce the RFC's performance budgets. | benchmarks tracked; regressions reviewed |

### 3.2 Coverage — the floor is a hard gate

- **The coverage floor (default ≥ 80% statement coverage) is enforced in CI.** A
  PR that drops total coverage below the floor, or that adds code materially below
  it for its package, **fails the build** — same severity as a compile error. This
  is not negotiable.
- Core logic packages are pure and fully fakeable — they are expected **well
  above** the floor (target ≥ 90%). Low coverage there is a design smell, usually
  a missing seam.
- Coverage is a floor, not the goal: tests must assert behaviour and invariants,
  not merely execute lines. Every MVP criterion and every ticket acceptance
  criterion maps to at least one test.
- Every bug fix starts with a failing regression test.
- Exclusions are narrow and explicit (e.g. generated code, thin `main`); they are
  listed in the coverage config and reviewed, never ad hoc.

### 3.3 Running tests

```bash
# Example gate (Go toolchain shown — adapt to the project commands in PROJECT.md).
go build ./...
go test ./...
go test -race ./...
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out   # must meet the floor
go vet ./...
staticcheck ./...          # or the chosen analyzer
golangci-lint run          # incl. size-cap linters (§2.6)
go test -run TestGolden ./... -update   # regenerate golden files (review diffs!)
go test -tags integration ./...         # gated, needs a suitable environment
```

CI runs build, test, the race/thread sanitizer, **coverage (hard gate)**, fuzz
smoke, static analysis, size-cap linters, formatting, and golden verification on
every PR. Merges are blocked on any failure.

---

## 4. Repository layout

Record the actual repository layout and package responsibilities in [PROJECT.md](PROJECT.md).
The generic layering principles above still apply where relevant; the project
map should describe the implemented structure rather than a template.

## 5. Work workflow (how a change happens)

1. **Pick a ticket.** Take the highest-priority unblocked ticket from
   `rfc/backlog/` (dependencies must be in `rfc/archive/`). If nothing fits,
   write a new ticket first.
2. **Start it.** `git mv` the ticket to `rfc/wip/`, set `state: WIP` and `owner`.
   Only one ticket per owner in `wip/` at a time.
3. **TDD the acceptance criteria.** Write failing tests → implement → refactor.
4. **Keep docs in lockstep** (§6). Update affected `.md` files in the same
   change.
5. **Run the full local gate** (§3.3).
6. **Finish it.** When every acceptance criterion + the Definition of Done (§7)
   is met, `git mv` the ticket to `rfc/archive/`, set `state: DONE`, and record
   the commit/PR + date at the bottom of the ticket.
7. **Spin off follow-ups** as new `backlog/` tickets — never silent scope creep.

Follow the RFC's phase order and PR sequence; keep every phase runnable. Do not
jump ahead to heavy/advanced subsystems before the light path and safe state
exist.

### Commit / PR conventions

- Small, reviewable commits; imperative subject; reference the ticket id
  (e.g. `<area>: stable multi-key sort (<TICKET-ID>)`).
- A PR maps to one ticket (mirror the RFC PR sequence where practical).
- CI green is mandatory before merge.
- **Never commit non-working code.** Every commit must **compile/build**, have the
  **full test suite passing**, and produce an app that **launches and runs without
  crashing**. "Non-working" means any of: does not compile, one or more tests
  failing, the app crashes, or it fails to launch. If your change isn't there yet,
  it isn't ready to commit — keep it local until it is.

---

## 6. Documentation policy (keep `.md` current)

Docs are part of "done", not an afterthought:

- **All docs stay up to date and show, don't just tell.** Every doc under `docs/`
  (and every README/help text) must reflect the current reality and include at
  least one concrete, working **usage example**. A doc that is stale or has no
  example is a defect.
- **Every feature updates its docs in the same change.** Help text, examples,
  and the relevant file under `docs/` must reflect reality.
- **Any machine-facing output is a versioned public interface.** Any change
  bumps/annotates the schema and updates the schema doc + golden tests.
- **The accepted RFC for the relevant scope is authoritative.** Approved
  deviations are folded back through an amendment ticket; report any mismatch
  between the RFC, code, CI, and observed behavior.
- **Config examples** (per supported format) are generated from the canonical
  model in documentation tests, not hand-maintained.
- `AGENTS.md`, this file, and `rfc/README.md` describe the
  process; update them when the process changes. `PROJECT.md` describes durable
  project context; update it when architecture, invariants, commands, or source
  links change.

---

## 7. Definition of Done

A feature/ticket is **not done** until all apply:

- [ ] **SOLID honoured** (§2.2): new variability sits behind an interface + registry
      (Open/Closed); no core `switch` edited to add a variant.
- [ ] **Extensibility/ports respected** (§2.4): no environment-specific import in
      the core; platform/tool specifics live behind ports; new backends would be
      additive.
- [ ] **Size caps met** (§2.6) or an explicitly justified, signed-off exception.
- [ ] **Coverage meets the floor** for changed code and module total not regressed
      (§3.2).
- [ ] Canonical model / registry metadata added where relevant.
- [ ] CLI and config representation where applicable.
- [ ] Capability / permission behaviour implemented and reported.
- [ ] Unavailable and race semantics handled (unknown ≠ zero; a resource
      vanishing is normal).
- [ ] Human and machine rendering both correct.
- [ ] Unit tests (+ property/integration/golden as applicable) green, including
      under the race/thread sanitizer.
- [ ] Help text and at least one example.
- [ ] No additional work performed by disabled/unused components.
- [ ] State migration handled if persisted data changed.
- [ ] Docs updated (§6), current, and carrying at least one working usage example.
- [ ] Builds cleanly, launches, and the full test suite passes — no non-working
      code committed (§5).
- [ ] Ticket acceptance criteria all checked.

---

## 8. Roadmap (phases → tickets)

The accepted RFCs and rfc/backlog/ are authoritative for scope, phases, and
dependencies. [PROJECT.md](PROJECT.md) may provide a short map to those sources, but must not
duplicate ticket status or acceptance checklists.

## 9. Releasing

Follow the project release process documented in [PROJECT.md](PROJECT.md) and its referenced
scripts/workflows. Do not assume the generic release pattern or invent a release
procedure when project-specific instructions are absent.
