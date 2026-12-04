# Security

## Report a vulnerability

Do not open a public issue for a security problem. Report it privately on GitHub:
[Security → Report a vulnerability](https://github.com/c1982/imece/security/advisories/new).

Give the release you use (for example v1.6.0), the platform, and the steps that show the problem. You get an answer within a week.

## Supported versions

Only the latest release gets fixes.

## Scope

Of most interest: a way into a network without its secret, a way for an agent or a task card to read the secret or
files outside the folders imece gives for a task, and a way for one member to run code on another member's machine
beyond what the README says a member can do. See [Trust and safety](README.md#trust-and-safety) for what a member
can do by design.
