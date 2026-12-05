# Changelog

## Unreleased

### Repository lifecycle

- Pause now excludes a repository from both scheduled checks and sync-all,
  while Sync now keeps working; resuming re-arms the schedule immediately
  instead of waiting out an old backoff.
- Every operation on one checkout (scheduled check, manual sync, repair, edit,
  pause and delete) now shares a single per-repository lock. Contending
  requests are refused with an explicit message instead of running two git
  processes against one directory.
- Deleting a repository now waits for any in-flight operation to finish. With
  the delete-files option, a path mismatch, symlink or non-directory still
  rejects the whole request so neither the record nor the disk changes.
- Repair remains restricted to diverged repositories: the old checkout is
  moved to a timestamped backup before re-cloning and renamed back into place
  if the clone fails, so a repository can never lose both copies.
- SIGTERM now stops new work, cancels in-flight clones and fetches and waits
  for them to settle. Cancellations leave the repository `queued` rather than
  `error`.
- Startup recovery now also removes interrupted `*.partial-*` clone
  directories and stale git lock files, and resets `queued`/`cloning`/
  `checking` states so no repository can stay stuck after a hard restart.

## 1.1.0 — 2026-12-04

### Repositories

- Added a branch picker that lists remote branches, skips ones already
  tracked, and adds several branches at once.
- A second branch is stored as `<name>-<branch>`.
- Added replace, backup and Select all to the branch picker.
- Added an Edit overlay for category, subfolder, flat layout and host folder.
  It moves the checkout under a lock and rolls back on failure.
- Added Repair for diverged and local-only checkouts. It keeps a timestamped
  backup, clones fresh, and restores on failure.
- Local-only commits are now marked `Diverged`.
- Custom subfolders now sit inside the category:
  `<category>/<subdir>/<owner>/<repo>`.

### Sessions and safety

- Sessions expire after 30 minutes without activity or 12 hours after login,
  whichever comes first. The login page explains an expired session.
- Added a repository lock for exclusive operations.
- Backup folder names follow the browser timezone, with the server timezone as
  the fallback.

### Interface

- Dark theme is the default. One button toggles between dark and light.
- Moved Sync all beside Refresh and gave Refresh an icon.
- Reserved the repair slot so row actions stay aligned.
- Nudged the status closer to the row actions.
- Updated the documentation, help and dashboard screenshot.

## 1.0.3 — 2026-12-03

### Improvements

- The same repository can now be tracked on more than one branch.
- A second branch is stored as `<name>-<branch>`, with slashes and other unsafe
  characters replaced by dashes.
- Adding the same repository and branch twice is still refused.
- Downloads include the branch folder in the filename.
- Updated the documentation.

## 1.0.2 — 2026-12-02

### Fixes and improvements

- The replace warning is now an overlay over the dashboard, with a dimmed and
  blurred background.
- Added a backup option, ticked by default, that keeps the old folder as
  `<name>.bak` instead of deleting it after a successful clone.
- The backup is restored automatically when the replacement clone fails.
- The delete confirmation is now an overlay over the dashboard, matching the
  replace confirmation.
- Updated the documentation.

## 1.0.1 — 2026-12-02

### Fixes and small improvements

- The sort control now applies the selected order. A new **Apply** button
  submits the form, with or without JavaScript.
- Added a **Last commit** sort.
- Fixed scheduler backoff so a configured interval above one hour is not
  shortened after a failure.
- A missing branch is now reported as `error` instead of `unreachable`.
- Added a replace confirmation when the destination folder already exists.
  The old folder is moved aside, deleted only after a successful clone, and
  restored if the clone fails.
- Updated the documentation and TODO list.

## 1.0.0 — 2026-12-02

First stable release.

### Repositories and hosts

- GitHub, GitLab and Codeberg support out of the box.
- Self-hosted hosts through the **Hosts** page or
  `REPOHERDER_ALLOWED_HOSTS`.
- Nested GitLab groups, a per-repository host folder, flat layout, categories
  and custom-directory subfolders.
- Per-host tokens, scoped to the matching host only.
- Private and loopback address blocking, with an explicit
  `REPOHERDER_ALLOW_PRIVATE_HOSTS` opt-in.

### Dashboard

- Branded dashboard with live stat cards, herd health and recently updated
  repositories.
- Comfortable and compact layouts.
- Search, sorting, download, pause/resume, sync now, sync all and optional
  checkout deletion.
- Light and dark theme toggle, with the system preference as the default.
- Bottom-left toasts and in-place sync/pause actions that keep the scroll
  position.
- Responsive sidebar with a mobile menu.

### Operations

- Argon2id admin password, in-memory sessions, session rotation and CSRF
  protection.
- Docker Compose packaging with a non-root container, read-only root filesystem
  and dropped capabilities.
- Five predeclared host-folder slots, custom clone roots and a documented path
  for adding more.
- Manrope and OpenMono served locally; new dog brand assets.
- Full documentation set: design, security, development, notes, TODO, release
  notes and a dashboard screenshot.
- Licensed under GPL-3.0-only.
