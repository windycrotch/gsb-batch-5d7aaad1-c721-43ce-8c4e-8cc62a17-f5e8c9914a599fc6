# rfc/ — tickets and work states

Every unit of work is a Markdown ticket. **The directory a ticket lives in is its
state**, and the `state:` front-matter field must always match it.

| Directory       | `state:` | Meaning                                    |
|-----------------|----------|--------------------------------------------|
| `rfc/backlog/`  | `TODO`   | Accepted, not started                      |
| `rfc/wip/`      | `WIP`    | In progress (max one per owner)            |
| `rfc/archive/`  | `DONE`   | Implemented, verified, completion recorded |

Changing state = edit `state:` (and `owner:` when starting) **and** `git mv` the
file into the matching directory, in the same commit.

## Ticket ids

`<PREFIX>-NNN`. New tickets use **`RBX`**. The older prefixes stay as they are:
the history (commits, code comments, docs) refers to them, so they are never
renumbered.

| Prefix | Scope |
|--------|-------|
| `RBX`  | runbox, from the move to this repository on (2026-12-01) |
| `GHA`  | runbox while it was `tools/gha-scaleset` in the lib-devops monorepo (GHA-001 … GHA-041) |
| `CFG`  | the configuration package (`internal/configuration`), while it was the separate module `libs/go/configuration` |
| `BASE` | BASE-001 (immutable releases) only: a lib-devops policy runbox's release workflow follows |

Known quirk: `GHA-017` was issued twice (two different tickets in `rfc/archive/`).
Refer to them by file name.

File name: `<id>-<kebab-title>.md`, e.g. `RBX-001-rename-identifiers.md`.

## Rules

1. **Self-sufficient.** Context (with a reproduction where it is a bug), goal,
   scope, design notes, acceptance criteria, validation.
2. **Respect `depends:`.** Start only when every dependency is in `rfc/archive/`.
3. **No silent scope creep.** Discovered work becomes a new `backlog/` ticket.
4. **Finish properly.** Tick the criteria, fill in *Completion*, set
   `state: DONE`, `git mv` to `archive/`.

## Template

```markdown
---
id: RBX-NNN
title: Short imperative title
state: TODO
owner: ""
priority: high | medium | low
depends: []
created: YYYY-MM-DD
found-in: <where/how it was found>
---

# RBX-NNN — Title

## Context
## Goal
## Scope
## Design notes
## Acceptance criteria
- [ ] ...
## Validation
## Completion
- Commit/PR:
- Date:
- Notes:
```
