# Notes and future ideas

## Why this exists

The original goal was a small, self-hosted app with four properties:

1. A web UI where a repository can be pasted and added.
2. A list of repositories with their current state.
3. A periodic check for new commits.
4. A local checkout that receives the update.

Existing tools covered parts of that, but not the whole flow:

- **git-sync** keeps one repository in a local directory, but it has no UI and
  one container is needed per repository.
- **Gitea Mirror** has a good UI and scheduler, but it mirrors into Gitea or
  Forgejo rather than a working directory.
- **Forks** has a useful add/clone/pull UI, but no built-in scheduler.
- **gickup** is a solid scheduled backup tool, but its configuration is a file
  and its output is not a normal checkout.
- **GitHub account syncers** clone every repository in an account rather than a
  chosen list.

RepoHerder is the small missing piece: a repo table, a timer, the git CLI and
one page.

## Decisions

- **Go**: one static binary, standard library HTTP/templates and low memory.
- **JSON state**: the working set is a short list; atomic writes are enough and
  there is no database to run or back up.
- **No JavaScript framework**: every action is a form. One small local script
  refreshes the repository list; CSS handles the presentation.
- **Default branch only**: a normal checkout with full history. All-branch
  mirroring is a separate feature.
- **Host allowlist over forge-specific code**: one HTTPS parser handles GitHub,
  GitLab, Codeberg and self-hosted servers, with nested groups where the host
  supports them.
- **Remove keeps files by default**: the confirmation overlay offers an explicit
  delete-checkout checkbox, with the path re-checked before deletion.
- **Dirty and diverged repositories are never rewritten**: the app reports and
  waits for a person.

## Future ideas

- Per-repository intervals.
- Optional all-branch and tag mirroring.
- A category manager for renaming categories or moving a repository between
  them. Categories remain implicit and one-per-repository.
- A "repair" action for diverged or force-pushed repositories, with an explicit
  confirmation and a backup of the old checkout.
- Import existing clones by scanning a root.
- Webhook-triggered checks for faster updates.
- Notifications through ntfy, Apprise or a webhook.
- A read-only API for status and manual sync.
- Prometheus metrics.
- Multi-user accounts and roles.
- Audit log of add, pause, sync and remove actions.
- Optional Git LFS content fetching.
- A screenshot and a short demo clip for the README.

## Open questions

- Should a force-push repair keep a snapshot of the old checkout, or just show
  the manual commands?
- Should the login limiter trust a configurable reverse-proxy header?
- Should the state file move to SQLite if a future version tracks thousands of
  repositories?
- Is a second clone root enough, or should the UI manage roots too? Managing
  mounts from inside a container is intentionally out of scope for now.
