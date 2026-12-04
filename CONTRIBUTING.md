# Contributing

Thanks for helping. Read these first:

1. [AGENTS.md](AGENTS.md): how work is tracked and the rules for every change
   (for people as well as agents).
2. [DEVELOPMENT.md](DEVELOPMENT.md): engineering rules: TDD, the coverage floor,
   size caps.
3. [PROJECT.md](PROJECT.md): architecture, domain invariants, package layout,
   commands.

In short:

- Bigger changes start as a ticket in [`rfc/backlog/`](rfc/README.md); open an
  issue or a draft PR with the ticket to discuss the design first.
- Keep each commit small and working, and update the docs, schema
  (`make schema`), examples and tests together with the code.
- `make gate` must pass. It runs vet, size caps, race tests and coverage
  (80% total, 80% per package unless `coverage-floors.txt` gives a reason).
- Bump `VERSION` (SemVer) when a change should be released.

By contributing you agree that your contribution is licensed under the
Apache License 2.0 ([LICENSE](LICENSE)).
