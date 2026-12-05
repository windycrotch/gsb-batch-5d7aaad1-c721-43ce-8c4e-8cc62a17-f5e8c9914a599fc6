# RepoHerder design

RepoHerder keeps local copies of git repositories up to date. GitHub, GitLab
and Codeberg work out of the box, and self-hosted servers can be enabled with a
host allowlist. You paste a
repository URL, choose a storage location, and the app clones it with full
history. A background scheduler checks the remote on an interval and
fast-forwards the local checkout when the remote moves.

## Goals

- One small Docker Compose service.
- Add and remove repositories from a web UI.
- Clone into a default directory inside the project, or another directory the
  container has been given access to.
- Keep normal working trees, not bare mirrors.
- Keep full git history.
- Poll repositories cheaply with `git ls-remote`.
- Update with a fast-forward only; never overwrite local changes.
- Make the current state obvious: last check, last commit, path, error.
- Keep runtime state under `data/` and checkouts under `repos/` by default.
- No telemetry, accounts, analytics or external assets.

## Non-goals

- Being a Git server.
- Browsing or editing source code.
- Running CI, builds or deployments.
- Storing credentials in the database.
- Managing every forge automatically. Self-hosted servers must be added to the
  host allowlist by the operator.
- Managing all branches and tags per repository. V1 keeps a full clone of one
  branch, the repository's default branch unless a branch is supplied.

## Architecture

```
browser
  |  HTML forms; small optional refresh script
  v
web (net/http + html/template)
  |  add, pause, sync, remove
  v
store (one JSON state file, atomic writes)
  ^
  |  status updates
scheduler (one goroutine + per-repo workers)
  |
  v
gitops (git CLI through os/exec, no shell)
  |
  v
local working trees under an allowed storage root
```

The app is one Go binary. Templates, CSS and brand assets are embedded with
`embed`. There is no database server, message queue or separate worker.

## Storage

Default layout:

```
data/
  state.json        repository list, status and admin password hash
  state.json.bak    previous state, replaced on each successful save
  logs/
    repoherder.log
  tmp/              temporary files; cleaned on startup
repos/              default clone root
  <category>/       optional category
    <subdir>/       optional custom subdirectory
      <host>/       optional host folder (Include host folder)
        <owner>/
          <group>/  nested GitLab groups
          <repo>/
        <repo>/     flat layout, owner folder omitted
    <owner>/        no subdirectory
      <repo>/
    <repo>/         flat layout without a subdirectory
  <subdir>/         custom subdirectory without a category
    <host>/
      <owner>/
        <repo>/
  <owner>/          no category or subdirectory
    <repo>/
  <repo>/           flat layout with no category or subdirectory
```

Host folders are off by default so existing GitHub paths stay
`repos/owner/repo`. Turning them on gives `repos/host/owner/repo`, which keeps
the same namespace on two hosts from colliding.

`REPOHERDER_DATA` changes the data directory. `REPOHERDER_ROOTS` is a
comma-separated list of clone roots. The first root is the default. Without an
explicit list, it is `repos/` beside `data/`, which is `./repos` in the default
project layout. The default root is created automatically. Extra roots must
already exist and be mounted in the container.

Compose also mounts up to five optional host folders at `/external/1` through
`/external/5`. Setting `REPOHERDER_HOST_PATH_1..5` in `.env` makes the matching
container path a visible root, labelled with the host path.

The web UI only offers roots from the configured environment. It never accepts a
free-text host path. This keeps destination paths inside directories the
operator deliberately mounted.

## Data model

```json
{
  "version": 1,
  "admin_password_hash": "argon2id$...",
  "custom_hosts": ["git.example.com"],
  "repos": [
    {
      "id": "8f3a1c2d",
      "url": "https://gitlab.com/group/subgroup/repo",
      "host": "gitlab.com",
      "owner": "group/subgroup",
      "name": "repo",
      "include_host": true,
      "category": "Tools",
      "subdir": "MyGame",
      "flat": false,
      "branch": "main",
      "folder": "repo-dev",
      "root": "/repos",
      "path": "/repos/Tools/gitlab.com/group/subgroup/repo",
      "added_at": "2026-12-02T10:00:00Z",
      "last_checked_at": "2026-12-02T10:15:00Z",
      "last_updated_at": "2026-12-02T10:15:02Z",
      "last_commit": "abc1234",
      "last_commit_at": "2026-12-02T12:34:56Z",
      "status": "ok",
      "message": "",
      "failures": 0,
      "next_check_at": "2026-12-02T10:30:00Z",
      "paused": false
    }
  ]
}
```

`folder` is optional and defaults to the repository name. A second branch of
the same repository uses a folder such as `repo-dev`.

`replace_backup` is present only while a replacement clone is running. It
records the folder moved aside so a failed clone can be rolled back.
`replace_keep` keeps that backup after a successful clone.

Status values:

| Status | Meaning |
| --- | --- |
| `queued` | Waiting for the first clone or the next attempt. |
| `cloning` | Clone in progress. |
| `checking` | Remote check in progress. |
| `ok` | Up to date. |
| `updated` | Updated successfully on the last check. |
| `dirty` | Local changes; fetched but not merged. |
| `diverged` | Local and remote histories cannot fast-forward. Repair keeps a backup and re-clones. |
| `unreachable` | Remote could not be reached; local copy kept. |
| `error` | Another operation failed. |
| `paused` | Scheduler skips this repository. |

A state file is written to a temporary file, synced, then renamed. The
previous file is kept as `state.json.bak`. A corrupt state file fails startup
instead of silently starting empty.

## Update lifecycle

1. Scheduler picks a repository whose `next_check_at` is due.
2. If the directory is missing, clone it.
3. Ask the remote for the branch head with `git ls-remote --heads`.
4. If the remote head equals the local `HEAD`, mark `ok` and schedule the next
   check without downloading anything.
5. Check `git status --porcelain`. If there are local changes, fetch only and
   mark `dirty`. The working tree is not touched.
6. Fetch the branch.
7. `git merge --ff-only origin/<branch>`.
8. On success, record the new commit and mark `updated` or `ok`.
9. On any failure, keep the existing checkout and schedule a retry with
   exponential backoff.

## Failure handling

| Situation | Behaviour |
| --- | --- |
| Clone fails | Remove the partial clone and mark `error`. Retry with backoff. |
| Folder already exists at the destination | Show a replace overlay. Never overwrite without it. |
| Local changes | Fetch only; mark `dirty`. |
| Local commits or force-push | Fast-forward fails; mark `diverged`. Repair keeps a backup and re-clones. |
| Category or layout edit | Lock the repository, check the destination, move the checkout, update state, roll back on failure. |
| Branch missing | Mark `error` with the branch name. |
| Remote deleted or unreachable | Keep the last good copy; mark `unreachable` or `error`. |
| Disk full or permission denied | Mark `error`; keep the existing copy. |
| Two syncs for one repository | Per-repository lock; the second attempt returns "already syncing". |
| Pause, repair, delete or edit while a sync runs | The same per-repository lock serializes them; the request is refused with an explicit "busy" message instead of racing the checkout. |
| Repair clone fails | The timestamped backup folder is renamed back into place; the repository never ends up with neither the old nor the new checkout. |
| Delete with local files, unsafe path or symlink | The path is re-derived and validated first; any refusal aborts the whole request, so the record and the disk are both left untouched. |
| SIGTERM mid-clone or mid-fetch | The scheduler stops admitting work, cancels in-flight git processes and waits for them to settle. An interrupted clone stays in its temporary directory; an interrupted fetch leaves the checkout valid. |
| App restarts mid-sync | On startup, `cloning` and `checking` become `queued`; stale `*.partial-*` clone directories and git lock files are removed, so every repository is schedulable again. |

### Lifecycle and locking

Every operation that touches one checkout — scheduled check, manual sync,
repair, edit/move, pause and delete — goes through a single per-repository
lock. A second concurrent operation is refused up front with
`ErrAlreadySyncing`; it never waits while holding an HTTP request and it never
starts a second git process against the same directory. Paused repositories
are skipped by the scheduler and by sync-all, but Sync now still works.
Resuming a repository resets its next-check time so it rejoins the schedule on
the following tick.

The scheduler owns a root context that every git operation derives from.
`Shutdown` cancels it and waits on a tracked worker group, so a SIGTERM cannot
orphan a clone. A cancellation is not recorded as a repository failure: the
repository is left `queued` with no backoff, and startup recovery reconciles
any directory debris before the first scheduled run.

## Security

- Non-root container; `cap_drop: ALL`; `no-new-privileges`; read-only root
  filesystem; temporary files under the data volume.
- No Docker socket.
- First-run admin account, session cookies, CSRF tokens, Origin checks and
  login rate limiting.
- Repository URLs are HTTPS only. GitHub, GitLab and Codeberg are always
  allowed. `REPOHERDER_ALLOWED_HOSTS` and the **Hosts** page add more hosts;
  they never remove the built-in three.
- Hostnames that resolve to loopback, link-local or private addresses are
  rejected unless `REPOHERDER_ALLOW_PRIVATE_HOSTS=true`. Adding a host from the
  UI uses the same check.
- Owner, group and repository names are validated and joined with
  `filepath.Join` only after a containment check. Existing symlinks in the
  destination path are rejected.
- Git runs through `os/exec` with an argument vector, never a shell.
- Minimal git environment: no terminal prompts, only HTTPS, no LFS smudge, no
  submodules, no system/global config.
- Each host's token comes from the environment and is only offered to that
  host. It is never written to the state file or rendered in the UI. Logs
  redact it.
- HTML is rendered with `html/template`; response headers include a strict
  Content-Security-Policy and frame denial.
- Request bodies are size-limited; login attempts are rate-limited.

## Web UI

- Server-rendered HTML, CSS only. All actions are normal form posts.
- App shell with a sidebar for Repositories, Hosts and How to use, a top bar
  for adding and syncing, and a fluid content area.
- Add form: a branch picker lists the remote branches, skips ones already
  tracked, adds the selected branches as separate checkouts, can select every
  untracked branch, and confirms before replacing an existing folder.
- Dashboard: stat cards, a compact add form with advanced options, repository
  rows, herd health by status, and recently updated repositories. The repo
  rows, stat cards, herd health and recent list refresh in place every five
  seconds.
- Manrope is the interface face; OpenMono is used for branches, commit IDs,
  paths and other machine metadata.
- The theme is dark by default. One button toggles between dark and light, and
  the choice is stored in a browser cookie.
- Backup folder timestamps follow the browser timezone, with the server
  timezone as the fallback.
- Action results appear as bottom-left toasts. Sync and pause actions refresh
  the dashboard in place so the page keeps its scroll position.
- Search by category, owner, name, path or status.
- Sort by category, owner, name, status, last check or last update; choose a
  comfortable or compact list. Both preferences are stored in a browser cookie.
- Change the admin password; a successful change rotates every session.
- **Hosts** page: the built-in hosts, hosts from the environment, and
  UI-added hosts. Adding one requires a trust confirmation; removing one only
  blocks new repositories on that host.
- Add form: URL, optional branch, optional category, optional host folder,
  optional flat layout, storage root or custom directory.
- Actions: download the last synced commit as a ZIP, sync now, sync all active
  repositories, pause/resume, edit the category or layout, repair a diverged
  checkout, remove from RepoHerder.
- Each repository row shows the last check (relative), last commit SHA and
  commit timestamp, the last synced timestamp, and its local path. Absolute
  timestamps are rendered as `<time>` values and converted to the browser's
  local timezone.
- Removing a repository keeps its files by default. The confirmation overlay has
  an explicit checkbox to delete the local checkout as well.
- Login and first-run setup are separate pages. Replace and delete
  confirmations are overlays on the dashboard.
- The theme is dark by default, with a single button toggling between dark and
  light.

## Decisions

- **Go over Rust/Python**: one static binary, standard library HTTP and
  templates, low memory, small dependency surface.
- **JSON state over SQLite**: the data is a short list; atomic JSON writes are
  enough and remove a database dependency.
- **No JavaScript framework**: core actions are forms. One small local script
  refreshes the dashboard in place. Theme and toasts are server-rendered, and
  core actions still work without JavaScript.
- **Default branch only**: a normal checkout with full history. Mirroring all
  branches and tags is a future feature.
- **Host allowlist over forge-specific code**: one HTTPS URL parser handles
  GitHub, GitLab, Codeberg and self-hosted servers. Nested groups are accepted
  for self-hosted hosts, while GitHub and Codeberg stay owner/repository only.
- **Host folder is opt-in**: existing GitHub paths keep their `owner/repo`
  shape. Users who track the same name on two hosts tick **Include host
  folder** instead of migrating every checkout.
- **Custom hosts are UI-managed but additive**: the built-in hosts stay
  allowed, and custom hosts are stored in `state.json`. This avoids editing
  Compose for a self-hosted server while keeping the built-in list predictable.
  Credentials stay in the environment; the UI never stores a token.
- **Remove keeps files by default**: deleting a checkout is opt-in. The delete
  path is re-derived from the stored root, category, host, owner and repository,
  so a tampered state file cannot point it at an arbitrary directory.

## Future ideas

- Optional all-branch mirror mode.
- Per-repository polling interval.
- Import existing clones by scanning a root.
- Optional webhook-triggered checks.
