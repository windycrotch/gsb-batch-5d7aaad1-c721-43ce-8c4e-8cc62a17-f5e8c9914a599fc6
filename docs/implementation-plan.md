# RepoHerder v1 Implementation Plan

> **Historical:** this is the original 0.1.0 implementation plan, kept for
> reference. The 1.0 app adds GitLab, Codeberg and self-hosted hosts, categories,
> custom directories, the branded dashboard, themes and a live overview.

**Original goal:** Build a single-service, Go web app that clones GitHub
repositories into local directories and keeps them fast-forwarded on a schedule.

**Architecture:** One static Go binary embeds server-rendered templates and CSS. A JSON state file stores repositories and status. A scheduler polls `git ls-remote`, and a small git wrapper performs clone/fetch/fast-forward through `os/exec` without a shell.

**Tech Stack:** Go 1.27, standard library, `golang.org/x/crypto/argon2`, system `git`, Docker Compose, Alpine runtime.

**Spec:** `docs/design.md`

## Global Constraints

- Runtime state lives under `data/` and checkouts under `repos/` by default; no loose project files.
- One Docker Compose service; `docker compose up -d --build` must be the start command.
- No JavaScript required for core actions. No telemetry, analytics, CDNs or external fonts.
- Original scope: GitHub-only. The current app supports GitHub, GitLab,
  Codeberg and self-hosted hosts. HTTPS-only repository URLs. Full clone of one
  branch with history.
- Never overwrite local changes, local commits or a diverged history.
- All documents live under `docs/`, except `README.md` and `LICENSE`.
- Commit messages use past tense, for example `Added repository URL validation.`
- Container runs non-root with `cap_drop: ALL`, `no-new-privileges` and a read-only root filesystem.

## Review Focus

- URL tricks (`..`, `%2e%2e`, encoded slashes, userinfo, ports, other hosts) must not escape the clone root.
- An existing symlink, file or non-empty directory at the destination must not be overwritten.
- Dirty, diverged and force-pushed repositories must keep their local copy.
- A manual sync and a scheduled sync for the same repository must not run together.
- Network, auth and disk failures must leave the last good checkout intact.

---

### Task 1: Configuration, URL validation and storage paths

**Files:**
- Create: `go.mod`
- Create: `internal/config/config.go`
- Create: `internal/config/config_test.go`
- Create: `internal/giturl/giturl.go`
- Create: `internal/giturl/giturl_test.go`
- Create: `internal/storage/path.go`
- Create: `internal/storage/path_test.go`

**Interfaces:**
- Produces: `config.Config`, `config.Root`, `config.Load(getenv func(string) string) (Config, error)`
- Produces: `giturl.Parse(raw string, allowedHosts []string) (giturl.RepoRef, error)`
- Produces: `storage.SafeJoin(root, owner, name string) (string, error)`
- Produces: `storage.CheckDestination(path string) error`

- [ ] **Step 1: Initialize the Go module**

Run `go mod init github.com/desynkro/repoherder` and create `go.mod` with Go 1.27. Keep dependencies empty for this task.

- [ ] **Step 2: Write the failing URL tests**

```go
func TestParseGitHubURLs(t *testing.T) {
    cases := []struct{ in, want string }{
        {"https://github.com/owner/repo", "https://github.com/owner/repo"},
        {"https://github.com/owner/repo.git", "https://github.com/owner/repo"},
        {"https://www.github.com/owner/repo/", "https://github.com/owner/repo"},
        {"github.com/owner/repo", "https://github.com/owner/repo"},
    }
    // Parse each, compare ref.URL.
}

func TestRejectsUnsafeURLs(t *testing.T) {
    bad := []string{
        "http://github.com/owner/repo",
        "https://gitlab.com/owner/repo",
        "https://github.com/owner/repo/tree/main",
        "https://github.com/owner/repo?x=1",
        "https://user@github.com/owner/repo",
        "https://github.com:443/owner/repo",
        "https://github.com/../repo",
        "https://github.com/owner/..",
        "file:///tmp/repo",
        "git@github.com:owner/repo.git",
    }
    // Parse each with allowed hosts {"github.com", "www.github.com"}; all must fail.
}
```

- [ ] **Step 3: Run the URL tests and watch them fail**

Run: `go test ./internal/giturl -v`
Expected: FAIL because the package or `Parse` does not exist.

- [ ] **Step 4: Implement `internal/giturl`**

`Parse` accepts an optional `https://` prefix, normalizes `www.github.com`, strips one trailing `.git` and trailing slash, rejects query, fragment, userinfo, ports, extra path segments and non-allowed hosts. It returns `RepoRef{Host, Owner, Name, URL}`. Owner and name must match `^[A-Za-z0-9][A-Za-z0-9_.-]*$` and must not be `.` or `..`.

- [ ] **Step 5: Run the URL tests**

Run: `go test ./internal/giturl -v`
Expected: PASS.

- [ ] **Step 6: Write the failing storage tests**

```go
func TestSafeJoinRejectsTraversal(t *testing.T) {
    root := t.TempDir()
    for _, name := range []string{"..", ".", "../x", "a/b"} {
        _, err := storage.SafeJoin(root, "owner", name)
        // err must be non-nil
    }
}

func TestCheckDestinationRejectsSymlink(t *testing.T) {
    root := t.TempDir()
    real := t.TempDir()
    // create root/owner -> real symlink, then CheckDestination(root/owner/repo)
    // must fail.
}
```

- [ ] **Step 7: Run the storage tests and watch them fail**

Run: `go test ./internal/storage -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 8: Implement `internal/storage`**

`SafeJoin` cleans the root, rejects empty and traversal components, joins `root/owner/name`, and verifies `filepath.Rel(root, dst)` does not start with `..`. `CheckDestination` rejects an existing path, a symlink at the destination, and any existing symlink component between the root and destination.

- [ ] **Step 9: Write the failing config tests**

```go
func TestLoadDefaults(t *testing.T) {
    cfg, err := config.Load(func(string) string { return "" })
    // DataDir == "data"; Addr == ":8080"; CheckInterval == 15m;
    // MaxConcurrent == 3; AllowedHosts contains github.com.
}

func TestLoadRejectsBadDuration(t *testing.T) {
    _, err := config.Load(func(k string) string {
        if k == "REPOHERDER_CHECK_INTERVAL" { return "soon" }
        return ""
    })
    // err must be non-nil.
}
```

- [ ] **Step 10: Run the config tests and watch them fail**

Run: `go test ./internal/config -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 11: Implement `internal/config`**

Defaults: `REPOHERDER_DATA=data`, `REPOHERDER_ADDR=:8080`, `REPOHERDER_CHECK_INTERVAL=15m`, `REPOHERDER_GIT_TIMEOUT=5m`, `REPOHERDER_MAX_CONCURRENT=3`, `REPOHERDER_ALLOWED_HOSTS=github.com,www.github.com`. `REPOHERDER_ROOTS` defaults to `repos/` beside the data directory; extra roots are comma-separated absolute or relative paths, resolved to absolute. The first root is the default. Reject intervals below one minute, non-positive timeouts and non-positive concurrency.

- [ ] **Step 12: Run the task tests and commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add go.mod internal/config internal/giturl internal/storage
git commit -m "Added configuration, GitHub URL validation and safe clone paths."
```

---

### Task 2: JSON state store

**Files:**
- Create: `internal/store/store.go`
- Create: `internal/store/store_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `store.Store`, `store.State`, `store.Repo`
- Produces: `store.Open(dir string) (*Store, error)`, `(*Store).Snapshot() State`, `(*Store).Repos() []Repo`, `(*Store).Repo(id string) (Repo, bool)`, `(*Store).Add(Repo) error`, `(*Store).Update(id string, fn func(*Repo)) (Repo, bool, error)`, `(*Store).Remove(id string) (bool, error)`, `(*Store).AdminHash() string`, `(*Store).SetAdminHash(string) error`

- [ ] **Step 1: Write the failing store tests**

```go
func TestOpenCreatesState(t *testing.T) {
    s, err := store.Open(t.TempDir())
    // err nil; Snapshot has version 1 and zero repos; state.json exists.
}

func TestAddPersistsAcrossOpen(t *testing.T) {
    dir := t.TempDir()
    s, _ := store.Open(dir)
    s.Add(store.Repo{ID: "abc", URL: "https://github.com/o/r"})
    s2, err := store.Open(dir)
    // s2.Repo("abc") exists and URL matches.
}

func TestCorruptStateFailsOpen(t *testing.T) {
    dir := t.TempDir()
    os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0600)
    _, err := store.Open(dir)
    // err non-nil.
}

func TestStateFileIsPrivate(t *testing.T) {
    // after Add, stat state.json mode must be 0600.
}
```

- [ ] **Step 2: Run the store tests and watch them fail**

Run: `go test ./internal/store -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 3: Implement `internal/store`**

Use one `sync.RWMutex`. Load `state.json`; a missing file creates a default state and saves it; malformed JSON returns an error. Save by marshaling indented JSON, writing `state.json.tmp` with `0600`, `Sync`, close, copying the old file to `state.json.bak`, then renaming the temp file. `Update` ignores an unknown ID and returns false. `Add` rejects duplicate IDs, URLs and paths. On open, a missing `state.json` with a valid `state.json.bak` restores the backup.

- [ ] **Step 4: Run the store tests**

Run: `go test ./internal/store -v`
Expected: PASS.

- [ ] **Step 5: Run the task tests and commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add internal/store
git commit -m "Added the JSON state store with atomic writes."
```

---

### Task 3: Git operations

**Files:**
- Create: `internal/gitops/runner.go`
- Create: `internal/gitops/runner_test.go`
- Create: `internal/gitops/testrepo_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `gitops.Runner` and `gitops.New(gitPath string, timeout time.Duration, token, allowedProtocols string) *Runner`
- Produces: `DefaultBranch(ctx, url string) (string, error)`
- Produces: `RemoteHead(ctx, url, branch string) (string, error)`
- Produces: `Clone(ctx, url, branch, dest string) (string, error)`
- Produces: `Head(ctx, path string) (string, error)`
- Produces: `CurrentBranch(ctx, path string) (string, error)`
- Produces: `IsClean(ctx, path string) (bool, error)`
- Produces: `Fetch(ctx, path string) error`
- Produces: `FastForward(ctx, path, branch string) error`
- Produces: `IsWorkTree(ctx, path string) bool`

- [ ] **Step 1: Write a local test-repository helper**

Create a bare repo and a working seed repo in `t.TempDir()`, commit a file, and push `main` to the bare repo. Use repo-local `user.name` and `user.email` so no host config is read.

- [ ] **Step 2: Write the failing git tests**

```go
func TestDefaultBranch(t *testing.T) {
    // bare repo with main; DefaultBranch returns "main".
}

func TestCloneKeepsHistory(t *testing.T) {
    // clone; file exists; `git rev-list --count HEAD` >= 1; branch == main.
}

func TestIsCleanDetectsModifiedFile(t *testing.T) {
    // clone; modify tracked file; IsClean returns false.
}

func TestFastForwardMovesToNewRemoteCommit(t *testing.T) {
    // clone; add commit to seed; push; Fetch; FastForward;
    // file content is the new content.
}

func TestFastForwardRefusesDivergedHistory(t *testing.T) {
    // clone; commit locally; commit and push remotely; Fetch;
    // FastForward returns an error and HEAD does not move.
}
```

- [ ] **Step 3: Run the git tests and watch them fail**

Run: `go test ./internal/gitops -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 4: Implement `internal/gitops`**

Run every git command with `exec.CommandContext` and an argument vector. Set a minimal environment: `PATH`, `HOME`, `TMPDIR`, `GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_LFS_SKIP_SMUDGE=1`, `GIT_ALLOW_PROTOCOL=<allowed>`. For production the allowed protocol is `https`; tests use `https:file`. `Clone` checks that `dest` does not exist, clones into `dest + ".partial-<random>"` in the same parent, then renames it into place. On any error, remove the partial directory. Never run submodules.

- [ ] **Step 5: Run the git tests**

Run: `go test ./internal/gitops -v`
Expected: PASS.

- [ ] **Step 6: Run the task tests and commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add internal/gitops
git commit -m "Added git clone, fetch and fast-forward operations."
```

---

### Task 4: Scheduler and failure handling

**Files:**
- Create: `internal/scheduler/scheduler.go`
- Create: `internal/scheduler/scheduler_test.go`

**Interfaces:**
- Consumes: `store.Store`, `gitops.Runner` methods.
- Produces: `scheduler.Git` interface, `scheduler.New(store *store.Store, git Git, interval, timeout time.Duration, maxConcurrent int, logger *slog.Logger) *Scheduler`
- Produces: `(*Scheduler).Recover() error`
- Produces: `(*Scheduler).Run(ctx context.Context)`
- Produces: `(*Scheduler).RunOnce(ctx context.Context, now time.Time)`
- Produces: `(*Scheduler).SyncRepo(ctx context.Context, id string) error`
- Produces: `scheduler.ErrAlreadySyncing`

- [ ] **Step 1: Write the failing scheduler tests**

```go
func TestRunOnceSkipsUnchangedRepository(t *testing.T) {
    // fake RemoteHead returns the same as Head; Fetch and FastForward not called;
    // status becomes ok.
}

func TestRunOnceUpdatesChangedRepository(t *testing.T) {
    // fake RemoteHead differs; IsClean true; Fetch and FastForward called;
    // status becomes updated.
}

func TestRunOnceKeepsDirtyRepository(t *testing.T) {
    // IsClean false; Fetch called; FastForward NOT called; status dirty.
}

func TestSyncRepoDoesNotRunTwice(t *testing.T) {
    // first fake call blocks; second SyncRepo returns ErrAlreadySyncing.
}

func TestFailureSchedulesBackoff(t *testing.T) {
    // RemoteHead error; failures == 1; next check is after now + interval.
}

func TestPausedRepositoryIsSkipped(t *testing.T) {
    // paused true; no git calls.
}
```

- [ ] **Step 2: Run the scheduler tests and watch them fail**

Run: `go test ./internal/scheduler -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 3: Implement the scheduler**

`Recover` turns `cloning` and `checking` into `queued` and sets `next_check_at` to now. `Run` ticks every 30 seconds and calls `RunOnce`. `RunOnce` processes repositories whose `next_check_at` is zero or due, not paused, with a concurrency limit. `SyncRepo` uses a per-repository in-flight map guarded by a mutex and returns `ErrAlreadySyncing` when present. The update flow matches `docs/design.md`:

- Missing directory: clone, then record `ok`.
- Same remote head: record `ok`.
- Dirty: fetch only, record `dirty`.
- Clean and changed: fetch and fast-forward, record `updated`.
- Fast-forward failure: record `diverged`.
- Any error: increment failures, record `error` or `unreachable`, schedule `interval * 2^(failures-1)` capped at one hour.
- Always update `last_checked_at` and `next_check_at`.

- [ ] **Step 4: Run the scheduler tests**

Run: `go test ./internal/scheduler -v`
Expected: PASS.

- [ ] **Step 5: Run the task tests and commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add internal/scheduler
git commit -m "Added scheduler with fast-forward updates and backoff."
```

---

### Task 5: Authentication and web handlers

**Files:**
- Create: `internal/web/auth.go`
- Create: `internal/web/auth_test.go`
- Create: `internal/web/session.go`
- Create: `internal/web/session_test.go`
- Create: `internal/web/server.go`
- Create: `internal/web/handlers.go`
- Create: `internal/web/server_test.go`
- Create: `internal/web/templates/*.html`
- Create: `internal/web/static/app.css`
- Create: `cmd/repoherder/main.go`

**Interfaces:**
- Consumes: `config.Config`, `store.Store`, `scheduler.Scheduler`, `giturl`, `storage`.
- Produces: `web.New(cfg config.Config, st *store.Store, sched *scheduler.Scheduler, logger *slog.Logger) *Server`
- Produces: `(*Server).Handler() http.Handler`
- Produces: `web.HashPassword(string) (string, error)`, `web.VerifyPassword(string, string) bool`

- [ ] **Step 1: Write failing password tests**

```go
func TestPasswordRoundTrip(t *testing.T) {
    hash, err := web.HashPassword("correct horse battery staple")
    // err nil; VerifyPassword(hash, password) true; wrong password false.
}

func TestPasswordHashDoesNotContainPlaintext(t *testing.T) {
    // hash must not contain the password.
}
```

- [ ] **Step 2: Run the password tests and watch them fail**

Run: `go test ./internal/web -run TestPassword -v`
Expected: FAIL because the package does not exist.

- [ ] **Step 3: Implement Argon2id password hashing**

Use `golang.org/x/crypto/argon2`, 64 MiB memory, 3 iterations, parallelism 2, 32-byte key, 16-byte random salt. Encode as `argon2id$v=19$m=65536,t=3,p=2$<salt>$<hash>` and compare with `subtle.ConstantTimeCompare`.

- [ ] **Step 4: Write failing session and handler tests**

```go
func TestFirstRunRedirectsToSetup(t *testing.T) {
    // GET / with empty store -> 303 to /setup.
}

func TestSetupCreatesAdminAndLoginWorks(t *testing.T) {
    // GET /setup, POST valid password + CSRF, follow redirect to /login;
    // POST login returns a session cookie; GET / returns 200.
}

func TestAddRepoRequiresCSRF(t *testing.T) {
    // logged-in POST /repos without token -> 403, no repo added.
}

func TestAddRepoRejectsNonGitHubURL(t *testing.T) {
    // logged-in, valid CSRF, URL http://... -> redirect error, no repo.
}

func TestSecurityHeaders(t *testing.T) {
    // GET / has Content-Security-Policy, X-Frame-Options, nosniff.
}
```

- [ ] **Step 5: Run the web tests and watch them fail**

Run: `go test ./internal/web -v`
Expected: FAIL because the handlers and templates do not exist.

- [ ] **Step 6: Implement sessions, CSRF and routes**

Sessions are random 32-byte tokens in an in-memory map with a 12-hour expiry. Cookie `repoherder_session` is HttpOnly, SameSite=Strict, Path=/, and Secure when configured. Authenticated POST forms carry a per-session CSRF token. Login and setup use a double-submit `repoherder_csrf` cookie. Login attempts are limited to five per client per 15 minutes.

Routes:

- `GET /healthz`
- `GET /setup`, `POST /setup`
- `GET /login`, `POST /login`, `POST /logout`
- `GET /`
- `POST /repos`
- `GET /repos/{id}/delete`, `POST /repos/{id}/delete`
- `POST /repos/{id}/sync`
- `POST /repos/{id}/pause`

All POSTs check Origin/Host and CSRF. Request bodies are capped at 64 KiB. The server sets `ReadHeaderTimeout=5s`, `ReadTimeout=15s`, `WriteTimeout=30s`, `IdleTimeout=60s`.

- [ ] **Step 7: Implement add, pause, sync and remove**

Adding validates the URL, root, branch, duplicates and destination, then stores `status=queued` and starts a sync in the background. Removing removes the record and keeps files unless the operator ticks the optional delete-checkout box. Sync starts a background sync. Pause toggles `paused`.

- [ ] **Step 8: Add templates and CSS**

Server-rendered layout with a header, add form, repository list, empty state, login and setup pages, with replace and delete confirmations as overlays. No inline scripts or styles. Status badges, last check, local path and action buttons. Dark theme by default, with a single light/dark toggle.

- [ ] **Step 9: Implement `cmd/repoherder/main.go`**

Load config, create the data/log directories, open the store, create the git runner and scheduler, recover stale states, start the scheduler and HTTP server, and shut down gracefully on SIGINT/SIGTERM. Support the internal askpass mode when `REPOHERDER_ASKPASS=1`.

- [ ] **Step 10: Run the web tests**

Run: `go test ./internal/web -v`
Expected: PASS.

- [ ] **Step 11: Run the task tests and commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add cmd internal/web
git commit -m "Added authentication, web handlers and the RepoHerder dashboard."
```

---

### Task 6: Visual polish and placeholder brand assets

**Files:**
- Create: `internal/web/static/brand/banner.svg`
- Create: `internal/web/static/brand/logo.svg`
- Create: `internal/web/static/brand/icon.svg`
- Create: `internal/web/static/brand/favicon.svg`
- Modify: `internal/web/templates/layout.html`
- Modify: `internal/web/static/app.css`

- [ ] **Step 1: Add the placeholder brand assets**

Use simple hand-written SVGs: a rounded square, three repository discs and a curved herding line, plus the RepoHerder wordmark. The banner is 1280×320, the logo 512×512, the icon 256×256 and the favicon 64×64. Keep them monochrome-friendly.

- [ ] **Step 2: Wire the logo and favicon into the layout**

Use the embedded static path. Add the favicon link and a compact logo mark in the header.

- [ ] **Step 3: Polish the CSS**

Keep the page narrow (max 1100px), use a system font stack, generous whitespace, clear status badges, keyboard focus styles, accessible contrast, responsive single-column layout below 720px and no external assets.

- [ ] **Step 4: Verify templates parse and pages render**

Run: `go test ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web
git commit -m "Added placeholder branding and polished the dashboard styling."
```

---

### Task 7: Docker, documentation and final checks

**Files:**
- Create: `Dockerfile`
- Create: `docker-compose.yml`
- Create: `.dockerignore`
- Create: `.env.example`
- Create: `Makefile`
- Create: `LICENSE`
- Create: `VERSION`
- Create: `README.md`
- Create: `docs/security.md`
- Create: `docs/development.md`
- Create: `docs/notes.md`

- [ ] **Step 1: Add the Docker image**

Multi-stage build with `golang:1.27-alpine`, `CGO_ENABLED=0`, `-trimpath -ldflags="-s -w"`. Runtime `alpine` with `git`, `ca-certificates` and `tzdata`; non-root user; `HEALTHCHECK` on `/healthz`.

- [ ] **Step 2: Add Docker Compose**

One service, `build: .`, port `${REPOHERDER_PORT:-8080}:8080`, `./data:/data`, `./repos:/repos`, commented `/projects` example, `PUID`/`PGID`, `cap_drop: ALL`, `no-new-privileges`, `read_only: true`, tmpfs `/tmp`, log rotation and the environment variables from the design.

- [ ] **Step 3: Add the example environment file**

Document `PUID`, `PGID`, `REPOHERDER_PORT`, `GITHUB_TOKEN`, `REPOHERDER_CHECK_INTERVAL`, `REPOHERDER_ROOTS`, `REPOHERDER_ALLOWED_HOSTS` and `REPOHERDER_SECURE_COOKIES`. No secret values.

- [ ] **Step 4: Write the README**

Trimmed version of the Pipeweaver layout: banner, tagline, short description, quick start, adding repositories, where files live, configuration table, security summary, tech stack, docs links and license. Keep it under roughly 150 lines.

- [ ] **Step 5: Write the docs**

`docs/security.md` explains the threat model and controls. `docs/development.md` covers local build and tests. `docs/notes.md` records future ideas and open decisions.

- [ ] **Step 6: Add the Makefile, license and version**

Make targets `build`, `test`, `vet` and `run`, with local Go caches under
`.cache/`. GPL-3.0-only license. `VERSION` started at `0.1.0`; the current release is
`1.1.0`.

- [ ] **Step 7: Run the final checks**

Run:

```bash
gofmt -w .
go vet ./...
go test ./...
docker compose config
```

Expected: no formatting changes, vet clean, tests pass, Compose config prints without errors. If Docker is unavailable, record that and still validate the YAML by inspection.

- [ ] **Step 8: Commit**

```bash
git add .
git commit -m "Added Docker packaging, documentation and project metadata."
```

---

## Self-review

- Spec coverage: storage, scheduling, failure handling, security, UI, Docker and docs each have a task.
- Every task has a failing test before implementation, except static assets and documentation, which have no behaviour to test.
- Type names and method signatures match across tasks.
- Review Focus inputs are covered by storage, gitops and scheduler tests.
