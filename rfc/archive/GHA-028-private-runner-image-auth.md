---
id: GHA-028
title: Pull a private runner image with registry credentials
state: DONE
owner: "dit-darius"
priority: medium
depends: []
created: 2026-11-16
found-in: owner request 2026-11-16 (host the runner image in a private registry)
---

# GHA-028 — Pull a private runner image with registry credentials

> **Accepted by the owner 2026-11-16** (answers below, under "Decisions").

## Context

The daemon pulls `runner.image` itself. Every runtime does this through one
call: `docker.EnsureImage` (`internal/runtime/docker/docker.go`), used by the
Docker backends' preflight and by the host runtime's preflight
(`internal/runtime/host/preflight.go`). The pull is
`ImagePull(ctx, img, image.PullOptions{})`, with no `RegistryAuth`. The Docker
API never reads `~/.docker/config.json`; only the `docker` CLI does. So a
private runner image works today only if someone pulled it on the host by hand
(`docker login` + `docker pull` as root). As soon as `runner.image` changes,
the preflight fails with `runner image … not present, and pulling it failed:
… denied`.

Runners themselves never pull the runner image: containers, network holders
and host-runtime rootfs exports all use the copy in the host's Docker. So
credentials for the runner image are needed **only by the daemon**, and never
reach a runner or a job.

Job images (`docker pull` inside a job) are a different path, already solved
by job logins and the registry cache (GHA-006, GHA-021). Not in scope here.

## Goal

When configured, the daemon pulls `runner.image` with registry credentials, so
the runner image can live in a private registry (first target: a private GHCR
package). Without credentials configured, behaviour is unchanged: anonymous
pull.

## Scope

- Per-profile credentials for the runner image's registry. Every profile may
  use a different image, hence a different registry.
- Used by every place the daemon pulls a runner image, today only
  `EnsureImage`, for all runtimes (sysbox-runc, runc, host).
- Secret handling exactly like the App key: a file path, an inline value, or
  env. Masked in `-print-config`. The file is read by the root parent and
  handed off to the dropped child (`privdrop` handoff).
- Docs: README (registry section, runner image), help, schema, examples
  (`99-advanced.yaml` sets every option), a new example for a private GHCR
  image.

Out of scope:
- A pull policy (`always` / re-pull a moved tag). Versions are immutable here;
  a new image is a new tag. Separate ticket if wanted.
- Credential helpers (`docker-credential-*`) on the host.
- Publishing the gha-scaleset **binary** to a registry.

## Design notes

**Config (per profile, free to override):**

```yaml
runner:
  image: ghcr.io/bigbadbyte/lib-devops/gha-runner:0.18.0
  imageAuth:
    username: bigbadbyte-bot            # registry user (GHCR: any non-empty name)
    passwordFile: /etc/gha-scaleset/ghcr-read.token   # or password: / env
```

- `runner.imageAuth.username`, `runner.imageAuth.password` (secret: inline,
  or env `GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD`; per aux profile
  `GHA_SCALESET_AUX_<P>_RUNNER_IMAGEAUTH_PASSWORD`), and
  `runner.imageAuth.passwordFile`. The env form is a first-class way, so a
  secret never has to sit in a file or in a config repository (GHA-029). Exactly one of `password` and
  `passwordFile`, the same rule as `app.privateKey`/`app.privateKeyFile`.
- Both empty means an anonymous pull.
- The registry comes from the image reference, normalized the way Docker does
  it (`docker.io` default). Credentials go only to that registry: Docker
  sends `RegistryAuth` only to the registry it pulls from, and the daemon
  never sends them anywhere else.
- `EnsureImage(ctx, img, pull, auth)` encodes `auth` into
  `PullOptions.RegistryAuth` (`registry.EncodeAuthConfig`).
- On a 401 or 403 the error names the registry and the user, never the
  secret.
- The secret is never logged or written to the state dir. It is not passed
  to the privilege helper; the dropped child pulls, the helper does not need
  it.

**GHCR specifics (validate live):** a classic PAT with `read:packages`, or a
fine-grained token with package read access, works as the password. Whether
a GitHub App installation token can pull a private GHCR package is not
verified. If it can, a later option `imageAuth.fromApp: true` could reuse the
profile's App credentials. Not in this ticket.

**Switching the published runner image to private** is an operator step that
needs this release first:
1. Deploy a release with GHA-028.
2. Configure `imageAuth`.
3. Run `-check` (preflight pulls with auth).
4. Make the GHCR package private.
5. `-check` again.

The release workflow pushes with `GITHUB_TOKEN` after `docker login`, so it
keeps working once the package is private.

## Acceptance criteria

- [x] `runner.imageAuth.{username,password,passwordFile}` per profile; schema,
      help, `-print-config` (password masked) and docs updated;
      `99-advanced.yaml` sets them.
- [x] Validation: `password` and `passwordFile` both set is refused;
      `username` without a secret is refused, and vice versa.
- [x] `EnsureImage` sends `RegistryAuth` when configured and none otherwise
      (unit test against the fake Engine API: header present and decoded, or
      absent).
- [x] `passwordFile` is read by the root parent and handed off to a `user:`
      child; the child never reads it from disk (unit test on the handoff
      list).
- [x] `GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD` (and the aux form) works with
      no file and no inline value, also for a `user:` child (test).
- [x] Secret never in logs, errors, `-print-config` or the state dir (test).
- [x] Live, bbb-invoices (substituted: a password-protected registry:3
      instead of a private GHCR package, since there is no read:packages token
      on the host; same Docker registry auth flow): without `imageAuth`,
      preflight fails with a clear error; with it, preflight pulls on
      sysbox-runc and host, via env and via `passwordFile` with `user:`.
      `docs/spikes/private-image-2026-11/results-bbb-invoices-2026-11-16.txt`.
      Original wording: a private GHCR copy of the runner image. Without
      `imageAuth`, preflight fails with a clear error. With it, preflight
      pulls, a sysbox-runc job runs, and a host-runtime job runs.
- [x] `make gate` passes.

## Validation

Unit tests (fake Engine API), plus the live check above with a scratch scale
set and a private copy of the image in a scratch GHCR package, deleted
afterwards.

## Decisions (owner, 2026-11-16)

1. "The scaleset image" is the **runner image** (`gha-runner`). Confirmed.
2. Credentials are `username` + `password` / `passwordFile` / env: one
   registry per image, no Docker `config.json`. Confirmed.
3. Secrets must also work from **env vars**. Covered above. Acceptance
   gains: env-only secret works, including for a `user:` child (the child
   inherits the daemon's env) and per aux profile.

## Completion

- Commit/PR: see `git log -- rfc/archive/GHA-028-private-runner-image-auth.md`
- Date: 2026-11-16
- Notes:
  - `runtime.PreflightSpec` carries `Auth`; `Docker.Preflight` now takes the
    spec (6 params exceeded the cap). `AppConfig.finalize` split out of
    `Config.finalize` (complexity cap).
  - The secret file is in the `user:` handoff list next to the App keys.
  - Released with the next gha-scaleset version (0.19.0; 0.18.x went to
    GHA-030 in parallel), together with the GHA-029 work to save CI runs. Making the published
    `gha-runner` package private is an owner step (example 17 lists the
    order).
