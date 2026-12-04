# The local API

Every running node serves a small HTTP API on the loopback interface. The CLI (`imece status`, ...), the MCP server
(`imece mcp`) and a dashboard all use it; none of them has another way to act on the node. The Go client is
`localapi.Client`.

## Connecting

- At start the node binds `127.0.0.1:<port>` (default 7811, `imece node --local-port`; 0 picks a free port), makes a
  random token and writes `{ "addr": "127.0.0.1:7811", "token": "..." }` to `<node dir>/local.json` with mode 0600. The
  file is replaced on every start and removed on a clean stop. A node that crashed or was killed leaves it; a
  `local.json` does not tell that the node runs (the lock on `node.lock` does: see [launcher.md](launcher.md)).
- Every request carries `Authorization: Bearer <token>`. Without it, or with a wrong token: `401`.
- The `Host` header must be the bound address (`127.0.0.1:<port>`) or `localhost:<port>`, else `403` (a guard against
  DNS rebinding). This check runs before the token check.
- Bodies and answers are JSON. A failure is `{"error": "..."}` with the status below.

| Status | Meaning |
| --- | --- |
| 400 | malformed JSON, an invalid task or an invalid key (`queue.ErrInvalid`), an unsafe file name, a file that does not exist, a relative path, a git failure |
| 401 / 403 | token / Host guard |
| 404 | no such task, stale result or running job (`queue.ErrNotFound`, `node.ErrNoJob`) |
| 409 | the state does not allow it, a stale attempt, a lost job, or a remote repository still being cloned |
| 502 | the other node answered with an error |
| 500 | anything else |

The local API never shows the network secret, and neither do the MCP server and the dashboard built on it: agents
read task text from other parties and must not be able to leak it. Only `imece secret` on the terminal prints it.

## Endpoints

All paths start with `/local/v1`. `{id}` is a task ID in this node's queue; `{owner}` is the owner's public key and
`{task}` the task ID of a job this node took (both as given by `next`).

| Method and path | Body | Answer |
| --- | --- | --- |
| `GET /status` | | `{key, fingerprint, name, network, connected, counts{tasks, jobs, peers}, events_cleared}`; `network` is the network id (derived from the secret, safe to show), `connected` the members connected directly now, `events_cleared` the ID of the last event the user cleared (0 if none) |
| `GET /peers` | | list of `{node_key, fingerprint, name, addrs, conn, last_seen, last_error}`; `conn` is `direct`, `relayed` (met through a relay, no direct path yet) or empty (not connected) |
| `GET /tasks?status=a,b` | | list of tasks, newest first; `status` is optional |
| `POST /tasks` | `{title, body, tags, after, priority, inputs, scope, size, allow_subtasks, id?, files?, repo?, report?}` (see "Files") | the task |
| `GET /tasks/{id}` | | the task, with note, question, feedback and submission |
| `POST /tasks/{id}/accept` | | `{receipt}` (the signed envelope); `409` naming the file when an output the result lists is missing or has another size |
| `POST /tasks/{id}/reject` | `{reason}` | `{}` |
| `POST /tasks/{id}/reopen` | `{body?}` (replaces the text) | `{}` |
| `POST /tasks/{id}/cancel` | | `{}` |
| `GET /stale?task=ID` | | stale results, all or of one task |
| `POST /stale/{id}/adopt` | | `{}`; the result becomes the task's submission |
| `GET /jobs` | | the tasks this node took, newest first |
| `POST /next` | `{tags?, wait_seconds?}` (0 to 50) | `{job}`, `null` when no work turned up |
| `POST /jobs/{owner}/{task}/heartbeat` | `{note?}` | `{lease_until}` |
| `POST /jobs/{owner}/{task}/commit` | `{message, tracked?}` | `{commit, files[], left[]?}`: every change in the job's clone (`<work dir>/repo`) as one commit by "imece worker", hooks off. With `tracked`, only the changes to tracked files: new files stay out and `left` names them, and a tree with nothing to commit gives `{left}` with no `commit`. 400 if the job has no clone or (without `tracked`) nothing changed, 404 if the job is not running |
| `POST /jobs/{owner}/{task}/submit` | `{summary, outputs, effort{seconds, tokens}, files?, repo?}` (see "Files") | `{job}` |
| `POST /jobs/{owner}/{task}/block` | `{question}` | `{}` |
| `POST /jobs/{owner}/{task}/release` | `{reason}` (required) | `{}`; the owner does not give the task to this node again until it reopens it |
| `POST /jobs/{owner}/{task}/subtasks` | like `POST /tasks` | the subtask, posted in this node's queue |
| `GET /receipts` | | receipts this node holds, newest first |
| `GET /events?after=N&limit=N` | | events with an ID above `after`, oldest first (limit default 100, max 1000) |
| `POST /events/clear` | | `{through}`: every event up to ID `through` is cleared. The dashboard shows only later events; the log keeps the rows, because agents read a task's history from it |
| `GET /stream?after=N` | | a server-sent event stream, see "The event stream" |
| `POST /inputs` | `{path, name?}` | the `{name, sha256, size}` reference of a local file stored on the node |
| `POST /inputs/upload?name=NAME` | the file's bytes | the `{name, sha256, size}` reference of the bytes, stored on the node (the dashboard's file picker) |
| `POST /tasks/{id}/export` | `{dir}` | `{files}`: the outputs of the task's result, written into `dir` |
| `GET /tasks/{id}/output?name=NAME` | | the bytes of one output file of the task's result (not `result.bundle`) |
| `POST /tasks/{id}/fetch` | `{repo}` | `{ref, original?, replayed?, note?}`: the code result, fetched into the repository |
| `POST /jobs/{owner}/{task}/inputs` | | `{inputs_dir, work_dir, repo_dir?, base?, remote?, branch?, base_branch?}`: the job's inputs, downloaded |

`POST /next` is a long poll. It uses the request's context: when the caller disconnects, the wait ends and the node
takes no task for it. A node that already holds a running job gets that job back at once.

## Files

The node runs in its own process, so every path in a request is an **absolute** path on the node's machine (`400`
otherwise); the Go client, the CLI and the MCP server make paths absolute before they send them. Paths given by the local
caller are trusted. Names that go on the wire (`name`, the names of outputs) must pass the rules of `docs/protocol.md`.
The conventions for code tasks (`repo.bundle`, `result.bundle`, the `imece-base:` line) are defined there too.

- `POST /tasks` also takes `files: [{path, name?}]` (each becomes an input, named `name` or the file's base name) and
  `repo: {dir, base?, scope?, paths?}`. For scope `snapshot` (the default) and `full` the node bundles `base` (default
  `HEAD`) of `dir` as the input `repo.bundle` and appends the `imece-base:` line to `body`; `paths` limits a snapshot. For
  scope `files`, `paths` are files and directories of the work tree under `dir`, and each file becomes an input named by
  its path relative to `dir`; `base` is not used. A `repo` whose scope differs from the task's `scope` is `400`.
  With `url`, or `remote: true` and `dir`, nothing is bundled: the worker clones the repository from `url` (or `dir`'s
  origin). `base` is pinned to a commit hash (with `dir` it must be on a remote-tracking branch, else `400`: push it
  first; with only `url` it is resolved by `git ls-remote`), and the lines `imece-remote: <url>` and `imece-base:
  <commit>` are appended to `body`. `branch` (only with a remote) adds the line `imece-branch: <branch>`: the branch the
  worker pushes to and pulls from. When `base` is a branch of the remote (with `dir`: a branch whose upstream is on
  that remote, or a remote-tracking branch; with `url`: a branch, or `HEAD`), the line `imece-base-branch: <branch>` is
  added too. A URL with a password, or a transport other than https and ssh, is `400`.
  `tip: true` (only with `url`) pins nothing and runs no git on this node: the line is `imece-base: tip`, `base` names
  the branch to start from (the line `imece-base-branch:`; empty or `HEAD` for the remote's default branch), and the
  worker starts from that branch's head when it clones. For an owner with no git or no access to the repository.
- `report: true` adds fixed steps to `body`, above the lines of its repository: the worker checks its own work, gives
  evidence files when it can, writes the summary for a person who is not a developer and opens a pull request from the
  work's branch if it may. A reopen with a new text that lacks them keeps them, as it keeps the repository's lines.
- `POST /jobs/{owner}/{task}/inputs` downloads the inputs into `inputs_dir`. When the task has `repo.bundle`, the node
  clones it once into `<work_dir>/repo` (asking again returns the same clone with the worker's commits) and returns the
  base commit from the task's text. For a remote code task the node clones the URL instead, at the base commit (for a
  `tip` task: the head of the base branch now, and `base` is that commit; the clone keeps it as `refs/imece/base`), with
  the user's git credentials and with hooks and submodules off. The clone keeps the URL as `origin`, with only the
  https and ssh transports, hooks and submodules off in its own configuration; with a branch, that branch is the
  upstream of the work branch (`git pull`, `git push`; `pull.rebase` false). The answer names `remote`, `branch` and
  `base_branch`. The clone runs on its own for up to 30 minutes; a
  request that waited 40 seconds for it gets `409` ("still being cloned") and asks again. A new clone gets the files
  that git ignores (build output, caches, downloaded packages) from the last clone of the same URL for the same owner,
  so the build tools need not make them again: from the clone of a job that ended, else from the newest folder of a
  job that does not run. The files move (they are not copied), only the paths that git ignores in both clones move, and
  none replaces a file of the new clone, so they never go into a commit. A task that needs a clean tree says so, and
  the agent runs `git clean -fdX`. The node removes the work directory when no attempt can use it again: when the job
  is accepted, stale, lost or failed, 7 days after it was rejected, released or blocked (if it was not taken again),
  and when no job names it. It looks every 10 minutes. Before it removes a clone with ignored files, it keeps that
  clone for the next one (one per owner and URL, for up to 30 days).
- `POST /jobs/{owner}/{task}/submit` also takes `files: [{path, name?}]` (uploaded as outputs) and
  `repo: {dir, base?}`: the commits of `dir` since `base` (default: the base named in the task) are bundled, uploaded as
  `result.bundle` and listed among the outputs, then the result is submitted.
- `POST /tasks/{id}/fetch` fetches `result.bundle` on top of the task's `repo.bundle` (for a remote code task: on top
  of the base commit, for a `tip` task the one commit the bundle needs, fetched from the remote into `refs/imece/base/<id>` if the repository lacks it) into the branch `imece/<id>` of
  the repository (`refs/heads/imece/<id>`). The checked-out branch, the index and the work tree are not touched, and a
  branch `imece/<id>` that a work tree has checked out is not moved (`400`). A snapshot's commits sit on a parentless
  commit; they are rebuilt on the commit the snapshot was taken from, so the branch merges like any other
  (`replayed: true`, new hashes; the commits as they came stay in `original`, `refs/imece/result/<id>`). When that cannot
  be done, `note` says why and the branch keeps them as they came. It works before and after acceptance; a task whose result has no `result.bundle` (scope `files`) is `400`: use `export`.
- `POST /tasks/{id}/export` refuses to overwrite a file that exists.
- `GET /tasks/{id}/output` is how the dashboard shows and saves a result's files. It always answers as an attachment, with
  `X-Content-Type-Options: nosniff` and a sandboxing Content Security Policy. Only plain text, images, audio, video and
  PDF get their own type; every other file (HTML, SVG and scripts too) is `application/octet-stream`, so a result never
  runs as a page.

## The event stream

`GET /stream` answers with `Content-Type: text/event-stream` and stays open. Each entry of the node's event log (see
`GET /events`) is sent as `id: <event id>`, `event: event` and `data: <the event as JSON>`. `?after=N` (or a
`Last-Event-ID` header) starts after event `N`; without either, only events that happen after the connection opens are
sent. The log is polled about three times a second, a comment line goes out every 15 seconds, and the stream ends when
the client leaves or the node stops. The token travels in the `Authorization` header like everywhere else, so a browser
reads the stream with `fetch`, not `EventSource`.

## The dashboard

The dashboard is not served here any more: `GET /` on this listener answers `404`. It is a page of the launcher
(`imece app`, see [launcher.md](launcher.md)), which runs the node in its own process and serves this same API, with no
token check of its own, under its own address and token (`/local/v1/...`). The dashboard therefore needs the node to run
from the app. A node started with `imece node` is headless: the CLI and the MCP server
work with it as always, and it has no web page.
