# TODO

## Account recovery

- Add a supported way to reset a forgotten admin password without hand-editing
  `data/state.json`.
  - Proposed CLI command: `repoherder reset-password` inside the container.
  - Read the new password from an interactive prompt or stdin.
  - Write the Argon2id hash atomically and require a restart so all sessions are
    invalidated.
  - Require shell/container access; do not expose a password-reset endpoint on
    the web UI.
- Keep the normal **Change password** page for users who still know the current
  password.

## Repository management

- Rename a category in bulk.
- Adopt an existing local clone instead of replacing it.
  - Confirm it is a Git checkout with the same remote and branch.
  - Keep local changes and untracked files; never overwrite them.
  - Disable Git hooks before the first fetch.

## Scheduler polish

- Clean orphaned `*.partial-*` checkout directories at startup after a hard
  crash.
- Rotate the application log while running, not only at startup.
- Periodically remove expired in-memory sessions.

## UI and screenshots

- Add a compact-view screenshot or a short demo clip.

## Exposure

RepoHerder is intended for a LAN or VPN. Do not port-forward the plain HTTP port
directly. If remote access is needed, put it behind HTTPS and set
`REPOHERDER_SECURE_COOKIES=true`.
