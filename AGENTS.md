---
version: 1.4.0
revised: 2026-11-16
author: netikras
---

# AGENTS.md — Start here

This file orients any agent (or human) working on **this project**.

> **Reusable across repos.** This file and DEVELOPMENT.md define shared
> process and engineering guidance. Keep project-specific facts in PROJECT.md;
> keep these shared manuals identical across repositories.

Read this file fully before doing anything.

## 0. After context compaction or summarization: AGENTS.md first

A session that continues from a summary has lost these rules. They are not
in the summary unless it carries them.

- **Resuming from a summary:** before any other step the summary lists, read
  this file (`AGENTS.md` at the repository root) in full and follow it. That
  includes the onboarding order in §1 and validating `PROGRESS.md` against
  the repository. Do this even when the summary's next steps look
  self-contained.
- **Writing a summary or handoff:** make its very first line
  `FIRST: read <absolute path to this repository>/AGENTS.md in full and
  comply with it before anything else.` Then list the session's working
  rules (commit identity, gate command and directory, approvals the
  supervisor granted). Then list the state and next steps.
- `PROGRESS.md` starts with the same pointer, so a session that only finds
  the handoff file still reads this one first.

---

## 1. Onboard by reading these, in order

Do not write code until you have read:

1. **[README.md](README.md)** — the project overview and links to operational
   and security details.
2. **[PROJECT.md](PROJECT.md)** — durable project context and the map to
   authoritative specifications. If absent, create it from verified repository
   sources before implementation; mark unresolved facts instead of guessing.
3. **[DEVELOPMENT.md](DEVELOPMENT.md)** — shared engineering and delivery rules.
4. **[rfc/README.md](rfc/README.md)** — ticket states and workflow.
5. **[PROGRESS.md](PROGRESS.md)** — current handoff, if present; validate it
   against the repository state.
6. **The RFC/ticket for the task** — acceptance criteria and applicable decisions.
   Read the WIP ticket that matches the requested component and task; do not pick
   an unrelated WIP ticket. If asked to choose new work and no matching WIP exists,
   select an unblocked backlog ticket according to rfc/README.md.
7. Skim docs/ only if that directory exists and contains material relevant to
   the task.

If you skip the project sources and shared development rules, you may miss an invariant.

---

## 2. How work is tracked

Tickets are Markdown files whose **directory equals their state**:

- `rfc/backlog/` → `TODO`
- `rfc/wip/` → `WIP` (one per owner at a time)
- `rfc/archive/` → `DONE`

Changing state = editing the `state:` front-matter field **and** `git mv`-ing the
file to the matching directory. Full rules and the ticket template are in
[`rfc/README.md`](rfc/README.md).

**Loop:** pick unblocked ticket → `git mv` to `wip/` (set `state: WIP`, `owner`)
→ TDD it → keep docs current → run the full gate → `git mv` to `archive/`
(`state: DONE`, record commit + date) → spin off any follow-ups as new
`backlog/` tickets.

Respect `depends:` — do not start a ticket whose dependencies are not yet in
`archive/`. Build in RFC phase order and keep every phase runnable.

**RFCs must be self-sufficient.** Each RFC/ticket has to be **thorough and clear
enough that any agent can pick it up cold and implement it** — goal, scope,
acceptance criteria, dependencies, and design notes all present — and it must
carry an **up-to-date `state:`** (`TODO`/`WIP`/`DONE`) that always matches the
directory it lives in. Keep the STATE current as work progresses; a stale state
is a bug.

### `PROGRESS.md` — rolling work handoff

Use the root `PROGRESS.md` as a compact, current handoff so a new agent session
can resume after context compaction, restart, or handoff. It is a **rolling
window of active work**, not a permanent activity journal, specification, or
duplicate ticket tracker.

Update it at meaningful work transitions, including when starting or drafting an
RFC, while an RFC is under review or being agreed, when a section or decision is
accepted, when implementation moves between RFC phases, when a bug or important
finding changes the plan, when validation changes confidence, and when work is
blocked or resumed. Record enough to resume: current focus and phase, relevant
RFC/ticket links, decisions and discoveries that still affect the work, verified
state/evidence where useful, blockers or open questions, and the next concrete
actions. Do not log every command or routine edit.

Keep only information needed for current or likely-next work. When an RFC is
archived, remove its completed work and milestones from `PROGRESS.md`; retain a
short reference only if an unfinished follow-up still depends on it, and link
that follow-up. Durable decisions and implementation history belong in RFCs,
their archive, source control, or the appropriate issue system.

Keep the first line of `PROGRESS.md` as the pointer to this file (§0).

At the start of a resumed session, read `PROGRESS.md` and verify its claims
against the current RFC state and working tree; the authoritative RFC and
repository state take precedence if the handoff is stale. Before ending a
session or handing work off, update the file if the active state, decisions,
findings, blockers, or next steps changed. If no work is active, keep the file
short and say so rather than retaining old history.

### PROJECT.md — durable project context

Keep this file concise and project-specific. It should orient an agent with the
system purpose and boundaries, important architecture and domain invariants,
repository layout, build/test/release commands, and links to authoritative RFCs
and operational documentation. Do not duplicate full specifications, ticket
acceptance criteria, or session progress.

Create PROJECT.md when it is missing, using verified facts from the README,
RFCs, source, Makefile, and CI. Label unresolved assumptions for verification.
Keep it current when durable project facts or source-of-truth links change.
Use PROGRESS.md for temporary work state and handoff details.

### Version and revision metadata

Both `AGENTS.md` and `DEVELOPMENT.md` have independent semantic versions in
their front matter, plus the current revision date (`YYYY-MM-DD`) and author.
Whenever either file changes, update that file's version, date, and author.
Apply SemVer consistently: PATCH for editorial fixes or clarifications that do
not change requirements; MINOR for additive, backward-compatible guidance;
MAJOR for incompatible changes to established process or requirements. Do not
add a changelog inside either file; repository history is the change history.

---

## 3. Two ways to work: interactive vs. headless

Every task runs in one of two modes. **Interactive is the default**, but the
supervisor sets the mode:

- **Set the mode once per session, not per task.** If no mode is specified,
  use **interactive** mode by default. Do not interrupt active reasoning with a
  prompt solely to set the mode; ask at a normal response boundary only if the
  answer materially changes what work can proceed. A stated session mode remains
  the default for every task that follows.
- **A mid-session mode request applies to the task in hand only.** If the
  supervisor later asks for a different mode, use it for the current task and then
  revert to the session default — **unless** they say to change the session
  default itself.

### Interactive mode
Collaborative and at your own pace. Think out loud and consider alternatives, but
do not interrupt an active reasoning or execution iteration with interactive
question prompts. Finish the current independent work first, then present
unresolved decisions and questions together in a normal response. Mark which
items block further work, give a recommended default where useful, and let the
supervisor answer selected items or defer the rest. Continue all work that does
not depend on an answer. Keep explicit approval gates for actions that require
approval.

### Headless (autonomous) mode
You are handed the task(s) and you run them to completion **without
interruption**. This mode has one rule above all others:

> **Do not stop to check in. Keep working.**

Concretely, in headless mode:

- **Do not pause for reassurance or approval that the task already grants.** Do
  not interrupt a reasoning or execution iteration with an interactive prompt.
  Required approval and access controls still apply; never bypass them. If access
  or a decision is genuinely required, finish independent work, then present the
  blocker at the next normal response boundary with the smallest useful scope.
- **Implement each task as thoroughly as you can** — code, tests, docs, and the
  Definition of Done (`DEVELOPMENT.md §7`) — before moving to the next.
- **Assume the supervisor is away.** They will review your work and answer
  questions later, in one batch. Your job is to have advanced the work as far as
  possible by the time they return.
- **You stop *only* when one of these is true:**
  1. the task (and any queued tasks) is **completely implemented**, or
  2. **every remaining angle is blocked** by an unanswered question in
     `QUESTIONS.md` (see below). Nothing left that you can advance.

### Questions → `QUESTIONS.md` (headless mode)
You will have questions. **Do not let them stop you.** Write them down and keep
going.

- Put consequential unresolved questions in **`QUESTIONS.md`** at the repo
  root when their answer could change scope, correctness, or safe continuation.
  Do not log routine implementation choices or minor uncertainties.
- For each recorded question, include: **(a)** the question, **(b)** its RFC/ticket
  link, **(c)** whether it is *blocking* or *non-blocking*, **(d)** the reasonable
  default you used meanwhile, and **(e)** alternatives worth considering.
- **Non-blocking question?** Log it and carry on — do not wait.
- **Blocking question?** Log it, then switch to any other part of the task that is
  *not* blocked by it and make progress there. Only when *all* angles are blocked
  do you stop.
- Do not emit interactive question prompts mid-task. In the next normal response
  or handoff, summarize every still-relevant open question, mark it blocking or
  non-blocking, and say what work continued. Let the supervisor answer selected
  questions and defer the rest.

### When you're blocked, don't guess-and-hardcode — abstract
A blocking question is never an excuse to stop early *or* to paint yourself into a
corner. Instead:

1. **Define a clean interface/port** for the undecided piece.
2. **Pick the option you judge best** and implement it behind that interface as
   the default. Note the choice (and why) in `QUESTIONS.md`.
3. **Make the alternatives trivially pluggable** through the same interface. If
   the supervisor later answers "use the other approach", swapping it in must be a
   small, localized change — a new implementation + registration (§4 rule 1),
   never a rewrite.

This way the work keeps moving and stays correct whichever way the answer lands.

---

## 4. Golden rules (violating these is a bug, not a style nit)

The project owner stresses these hardest — **SOLID, clean code, a hard coverage
floor, capped unit sizes, and pervasive extensibility**. Details in
`DEVELOPMENT.md §0` (prime directives), §2 (architecture), §3 (testing). Domain
invariants come from the RFC.

**How we build (enforced in CI):**

1. **SOLID, always** — one reason to change per type; extension points are
   interfaces; depend on abstractions. Adding a variant = *adding a type +
   registering it*, never editing a `switch`. (`DEVELOPMENT.md §2.2–2.3`)
2. **Extensible & portable by default** — ports-and-adapters core (§2.4). The
   core imports nothing environment-specific; new variants
   (behaviours/formats/transports/adapters) **and new backends/platforms** are
   additive. If a change would need a core edit or a central switch to support a
   variant, redesign.
3. **Clean code, capped size** — honour the hard caps in `DEVELOPMENT.md §2.6`
   (function/file/interface/nesting limits, etc.). Big units = split.
4. **Coverage floor, TDD first** — failing test, then code, then refactor; the
   coverage floor is a hard CI gate (§3.2). Fakes live in a dedicated test-util
   package.
5. **Docs move with code** — update the relevant `.md` in the same change; any
   public interface/schema is a versioned interface.

**Domain invariants (from the RFC):** Keep the project-specific invariants in
[PROJECT.md](PROJECT.md), cross-referenced to their accepted RFCs. This shared
guide states the process and engineering rules; it does not duplicate them.

---

## 5. Practical commands

```bash
# Example gate (shown for a Go toolchain — adapt to your stack).
<build all>
<run tests>
<run tests with the race/thread sanitizer>
<vet / static analysis / lint>
<run gated integration tests>   # needs a disposable environment
```

A change is done only when it meets the **Definition of Done** in
`DEVELOPMENT.md §7` and its ticket's acceptance criteria.

For behavior that crosses a system boundary, do not rely on syntax or lint alone
when a stronger safe check is available. Validate the rendered or serialized
result against the consuming schema or runtime, and use a server-side dry run or
integration check where applicable and authorized.

When using Git, stage only the intended paths. Before commit or handoff, inspect
the exact staged and unstaged diffs and check for unrelated files, secrets, and
generated artifacts; avoid blanket staging commands such as `git add -A` or
`git add .`.

---

## 6. Command and filesystem scope

Before running a command, review its paths and side effects. Keep reads,
searches, and writes within the task's project scope; do not inspect a parent
directory if that exposes unrelated projects. If more access is needed, request
one scope large enough for the project work, rather than a broad parent or a
deeply nested path that will require repeated requests.

---

## 7. When the spec is wrong or unclear

Do **not** silently deviate. Treat the accepted RFC and any user-designated
reference configuration or artifact as the specification for the requested
scope. Do not invent, add, remove, or "correct" settings based on assumptions;
an incomplete excerpt is not evidence that an omitted setting is absent.

When the RFC, another authoritative reference, code, CI guards, and observed
runtime behavior disagree, inspect the relevant evidence and identify which
requirement is intended and which behavior is actually enforced. The accepted
RFC remains authoritative for product behavior; code or CI behavior does not
silently amend it. Report the mismatch and its impact. For ambiguity or
contradiction, present the evidence and a recommended resolution at a normal
response boundary, without interrupting the current reasoning iteration. Open an amendment ticket using the ID convention in `rfc/README.md`,
titled `RFC amendment: ...`. State the change and rationale, get it accepted,
then fold it back into the relevant accepted RFC. Present deviations as proposed
amendments.
