# Security

RepoHerder is designed for a trusted homelab network. It has a small attack
surface, but it still clones code from the internet and writes to local disks.
Treat the web UI as an administrative interface.

## Threat model

| Input | Risk | Control |
| --- | --- | --- |
| Repository URL | SSRF, command injection, path traversal | HTTPS-only, host allowlist, private-address rejection, strict owner/name parsing, argument-vector git calls |
| Repository contents | Malicious hooks, filters, submodules, LFS | No shell, no submodules, no LFS smudge, no hooks, no code browsing |
| Web UI | Unauthorised access, CSRF, session theft | Login, Argon2id, session cookies, CSRF tokens, Origin checks, security headers |
| Storage root | Writing outside the mounted directory | Root allowlist, `filepath.Rel` containment, symlink rejection |
| Git credentials | Token leakage | Environment only, `GIT_ASKPASS`, never stored or rendered |
| Container | Host compromise | Non-root, `cap_drop`, `no-new-privileges`, read-only rootfs, no Docker socket |

## Repository links

Only `https` URLs are accepted. `http`, `file`, `ssh`, `git` and `ext` URLs are
rejected. GitHub, GitLab and Codeberg (with their `www.` forms) are always
allowed. `REPOHERDER_ALLOWED_HOSTS` and the **Hosts** page add more hosts; a
port must be part of the entry, such as `git.example.com:8443`. User
information, query strings and fragments are rejected.

Owner, group and repository names are restricted to
`[A-Za-z0-9][A-Za-z0-9_.-]*` and are never used as shell input. GitHub and
Codeberg accept exactly `owner/repository`. Other allowed hosts accept nested
groups, up to eight path components, for GitLab-style namespaces. Copied
branch or file views such as `owner/repo/tree/main` are rejected.

Hostnames that resolve to a loopback, link-local, multicast or private address
are rejected when a repository is added. Set
`REPOHERDER_ALLOW_PRIVATE_HOSTS=true` only when you deliberately run a
self-hosted server on your LAN. The host allowlist remains the primary control:
a hostname not listed there is never contacted.

Listing branches uses the same HTTPS host checks and the same per-host
credentials as the clone.

A DNS lookup is done once when the repository is added; a hostname that later
changes to a private address is not re-checked. For a hostile network, use a
fixed IP or a local DNS record.

## Custom hosts

The **Hosts** page lets the admin add a hostname without editing `.env`. Adding
one requires a trust confirmation, is written to `data/state.json`, and is
logged with the client address. The built-in public hosts cannot be removed.

This page does not bypass the other controls: the hostname must pass the same
syntax checks, private and loopback addresses are still rejected unless
`REPOHERDER_ALLOW_PRIVATE_HOSTS=true`, and tokens still come only from the
environment. Removing a host stops new repositories on it; existing
repositories keep their stored URL and continue to sync.

Only add a server you control or trust. RepoHerder runs git against it and keeps
the code it serves. A host on your network can also be used to probe internal
services.

## Filesystem

Repositories are cloned to
`<root>/<category>/<subdir>/<host>/<owner>/<name>`, with the category,
subdirectory and host folder optional. A flat layout omits the owner and group
folders. A second branch of the same repository uses `<name>-<branch>` instead
of `<name>`. Nested groups become extra directories. The root must be one of the paths in `REPOHERDER_ROOTS`.
`internal/storage` checks the joined path stays inside the root and rejects
symlinked components. Category, host, group and subdirectory names are limited
to safe path components; slashes, `..`, control characters and similar names
are rejected. An existing destination is never overwritten without an explicit
confirmation.

The branch picker uses the same confirmation before replacing any selected
folder.

Replacing a folder moves it to a sibling named
`<destination>.bak.<timestamp>` before cloning. The timestamp follows the
browser timezone cookie, falling back to the server timezone. If two
replacements happen in the same second, a short suffix is added. The backup is
kept by default; unticking the box deletes it only after the clone succeeds.
If the clone fails, the old folder is moved back either way. The overlay warns that local changes,
uploads and untracked files are only kept when the backup is kept.

Editing a repository's category or layout moves the checkout to a new path
under the same root. The destination is checked first, the repository is locked
so a sync cannot run, and the move is reversed if the state update fails.

The web UI never accepts a free-text host path. To add a location, set
`REPOHERDER_HOST_PATH_1..5` in `.env`; Compose mounts those paths at
`/external/1..5`. For custom mounts, add the volume to Docker Compose and add
the container path to `REPOHERDER_ROOTS`.

## Git

Git is invoked with `os/exec` and an argument vector, never through a shell.
The environment is minimal:

- `GIT_TERMINAL_PROMPT=0` prevents hangs.
- `GIT_ALLOW_PROTOCOL=https` limits transfers to HTTPS.
- `GIT_LFS_SKIP_SMUDGE=1` stops LFS filters from fetching content.
- `GIT_CONFIG_NOSYSTEM=1` and `GIT_CONFIG_GLOBAL=/dev/null` ignore host config.
- `--no-recurse-submodules` is always used; submodules are never initialised.
- Every command has a timeout.

A dirty working tree is fetched but never merged. A diverged or force-pushed
history is marked for repair; repair keeps a timestamped backup and clones the
branch fresh.

## Authentication

- The first-run setup creates a single admin password. Passwords must be at
  least 12 characters.
- Passwords are stored as Argon2id hashes: 64 MiB memory, 3 iterations,
  parallelism 2, 32-byte key, random 16-byte salt.
- Password hashing and verification are limited to two concurrent operations to
  cap memory use.
- Sessions are random 32-byte tokens kept in memory. They expire after 30
  minutes without activity or 12 hours after login, whichever comes first. The
  dashboard's 5 second refresh does not count as activity. Restarting
  RepoHerder logs everyone out.
- Session cookies are `HttpOnly`, `SameSite=Strict` and optionally `Secure`.
- Sort and view preferences use separate `HttpOnly`, `SameSite=Lax` cookies and
  contain no sensitive data.
- The browser timezone is stored in a non-sensitive `SameSite=Lax` cookie so
  backup folder names match the local clock. It is only used with
  `time.LoadLocation` and is never trusted for authentication.
- Absolute timestamps keep a machine-readable `<time datetime>` value and are
  displayed in a short browser-local 12-hour format. The browser timezone is
  sent only in the preference cookie above, for backup folder names.
- Login is limited to five failed attempts per client IP per 15 minutes.
- Changing the password requires the current password, rotates every session,
  and issues a fresh session cookie to the current browser.
- Authenticated forms use a per-session CSRF token. Login and setup use a
  double-submit CSRF cookie.
- POST requests with an `Origin` or `Referer` header must match the request
  host, the configured `REPOHERDER_PUBLIC_URL`, or a browser
  `Sec-Fetch-Site: same-origin` signal.
- An opaque `Origin: null` is accepted only because the request still has to
  carry a valid CSRF token; a cross-site page cannot read that token.

The login limiter uses `RemoteAddr`. Behind a reverse proxy, every client may
appear to be the proxy. Use proxy-level rate limiting if that matters.

## HTTP headers

Every response includes:

- `Content-Security-Policy` with `script-src 'self'`, `style-src 'self'`,
  `frame-ancestors 'none'` and `form-action 'self'`.
- `X-Content-Type-Options: nosniff`
- `X-Frame-Options: DENY`
- `Referrer-Policy: no-referrer`
- `Cross-Origin-Opener-Policy: same-origin`

The UI uses one small local script for live status refreshes. Theme and toasts
are server-rendered. It has no framework, no CDN assets, no inline scripts, no
inline styles and no external fonts; Manrope and OpenMono are served from the
embedded static directory. Every core action still works with JavaScript
disabled, apart from the in-place refresh.

## Container

`docker-compose.yml` runs the app as a non-root user with:

- `cap_drop: ALL`
- `no-new-privileges:true`
- a read-only root filesystem
- a small tmpfs at `/tmp`
- no Docker socket
- log rotation

The data and repository volumes, plus any additional clone roots, are the only
writable paths.

## Credentials

Tokens are read from the environment. `REPOHERDER_GITHUB_TOKEN`,
`REPOHERDER_GITLAB_TOKEN` and `REPOHERDER_CODEBERG_TOKEN` cover the built-in
hosts; `REPOHERDER_HOST_TOKENS` covers self-hosted servers. They are passed to
git through the environment and `GIT_ASKPASS`, never through a URL or
command-line argument. The askpass helper reads the host from git's prompt and
only returns the token configured for that host. Tokens are not written to
`state.json` and are not rendered in the UI. Logs do not print them.

Use a fine-grained token with read-only access to the repositories RepoHerder
should clone. Public repositories do not need a token.

## Deployment checklist

- Keep the UI on your LAN or behind a VPN.
- If exposing it through a reverse proxy, terminate TLS there and set
  `REPOHERDER_SECURE_COOKIES=true`.
- Do not publish the port directly to the internet.
- Keep `data/` and `repos/` backed up; they hold the admin hash, repository
  list and checkouts.
- Keep the token in `.env` or your orchestrator's secret store, with restrictive
  file permissions.
- Review new clone roots before adding them.
- Update the image and dependencies regularly.

## Known limitations

- Single admin account; no multi-user roles, 2FA or audit log.
- DNS is checked when a repository is added, not on every sync.
- No webhook support; checks are interval-based.
- In-memory sessions are lost on restart.
- Removing a repository keeps its files unless the operator ticks the explicit
  delete-checkout box. That deletion re-derives the path from the configured
  root and rejects symlinks, mismatched paths and non-directories.
- ZIP downloads require a login, re-derive the checkout path the same way, and
  stream `git archive HEAD`. They contain tracked files at the last synced
  commit, not `.git`, untracked files or uncommitted changes.
- Repair always uses a fresh clone with a backup. It never resets a diverged
  checkout in place.
- No upload, file browser or code execution features, by design.

## Reporting a problem

Open a private security advisory in the project repository. Do not include
tokens, private repository contents or full `data/state.json` files in a public
issue.
