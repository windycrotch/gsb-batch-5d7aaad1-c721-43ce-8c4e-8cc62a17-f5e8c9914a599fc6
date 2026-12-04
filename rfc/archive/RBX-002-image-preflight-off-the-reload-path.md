---
id: RBX-002
title: A new runner image is preflighted in the background, not inside the config reload
state: DONE
owner: "dit-darius"
priority: high
depends: []
created: 2026-12-01
found-in: live test of 1.0.0 on bbb-invoices (2026-12-01), `systemctl reload` after changing runner.image
---

# RBX-002 — A new runner image is preflighted in the background, not inside the config reload

## Context

On bbb-invoices, `runner.image` was changed and the daemon reloaded
(`systemctl reload runbox`). The reload never finished: no "config
reloaded" line, `runbox_config_reloads_total` stayed absent, later reloads
queued behind it. A goroutine dump showed the reload goroutine in
`supervisor.updateLive` -> `preflightImage` -> `host.Preflight` -> `rootfs`
-> privilege helper `UnpackImage`: for the `host` runtime, preflight unpacks
the image (1.9 GB) before it is accepted, and that ran synchronously on the
reload path, holding the whole reload (all profiles, all other keys) for
minutes, up to its 15-minute timeout.

## Goal

A config reload returns at once whatever the image. A changed runner image
is checked in the background; runners keep the previous image until the
new one passed; a failing image keeps the previous runner settings (rfc
GHA-029 §4, unchanged); a newer image supersedes a pending check.

## Design

`cmd/runbox/imagepreflight.go`: `updateLive` applies every other change at
once, keeps the previous image in the profile, and starts the preflight in
a goroutine (timeout 15 min, cancelled by a newer image or shutdown, a
generation number identifies the pending one). When it passes, only the
image and its credentials are swapped into the profile's current settings
and the scaler gets the new template. Profile reads and writes go through a
mutex (`profile`, `setProfile`, `swapProfile`).

## Acceptance criteria

- [x] `updateLive` returns while a preflight blocks; the image is not
      applied before the preflight passed; a newer image cancels the older
      one, which is never applied (`TestSupervisorPreflightDoesNotBlockReload`).
- [x] Failing image keeps the previous settings; unchanged image is not
      pulled again; other changes apply at once (`TestSupervisorPreflightsNewImage`).
- [x] `-race` clean; `make gate` passes.
- [x] Live: on bbb-invoices, a reload with a new image returns and logs
      "config reloaded" immediately, then "new runner image ready".

## Completion
- Commit/PR: see git log (RBX-002)
- Date: 2026-12-01
- Notes: found by the 1.0.0 live test; likely present since GHA-029 for
  the host runtime (Docker runtimes only pull, which is usually quick).
