# The imece protocol, version 1

> **Note.** This describes v1 (founder, invites, member certificates, TLS between fixed addresses). Version 2
> replaces membership and transport: a network secret, discovery on the public IPFS
> network, `/imece/auth/1` and HTTP on libp2p streams. The task, grant, submission, receipt and blob rules below are
> unchanged in v2; this document is to be rewritten for v2.

This document is the protocol. A node written in any language that follows it can join a network. The Go code in this
repository is one implementation of it.

## Roles

Every node plays both roles.

- **Owner:** has a queue of tasks. It is the only writer of that queue.
- **Worker:** connects to an owner, claims a task, does it and hands the result back to that owner.

There is no server. A worker must be able to dial the owner (a public address or a shared VPN). An owner that is offline
gives out no work, and results for it wait at the worker.

## Identity

- A node is an **Ed25519 key pair**. Its public key, base64url without padding, is its identity everywhere in the
  protocol. A node's name is a label and nothing depends on it.
- A network is a second Ed25519 key pair, the **network key**, held by the node that founded the network.

## Signed envelopes

Every object that must be verifiable later travels in an envelope:

```json
{ "type": "grant", "payload": "<base64 of the JSON payload>", "key": "<signer's public key>", "sig": "<base64 signature>" }
```

- `payload` and `sig` use standard base64 with padding.
- The signature is Ed25519 over these bytes: the ASCII text `imece/v1`, a line feed, the `type`, a line feed, then the
  payload: the JSON bytes that `payload` decodes to (not the base64 text). A verifier decodes `payload` and checks the
  signature over exactly those bytes.
- A reader verifies against the envelope's own `key`, and then checks separately that this key was allowed to sign.
- A reader never re-serialises JSON to verify. Unknown payload fields are ignored.

| Type | Signed by | Payload |
| --- | --- | --- |
| `member` | network key | `v, network, node_key, name, issued_at, expires_at` |
| `revocations` | network key | `v, network, seq, revoked[]` |
| `addr` | the node | `v, node_key, addrs[], seq` |
| `grant` | owner | `v, task, attempt, owner_key, worker_key, claimed_at, lease_until` |
| `submission` | worker | `v, task_id, attempt, owner_key, worker_key, summary, outputs[], claimed_at, submitted_at, effort, parent?` |
| `receipt` | owner | `v, submission` (the worker's whole envelope), `accepted_at, size` |

Times are Unix seconds. `v` is 1.

## Membership

- A **member certificate** is a `member` envelope. It is valid when it is signed by the network key, names this network,
  has not expired, and its `node_key` is not on the revocation list. It lasts 30 days.
- An **invite** is the text `imece1:` followed by the base64url JSON `{network, founder, addr, code}`. The code works
  once. The joining node dials `addr`, checks that the server holds the `founder` key and a valid member certificate of
  `network`, and calls `POST /v1/join`.
- A member renews with `POST /v1/renew` at the founder when a third of the certificate's life is left.
- The **revocation list** with the highest `seq` wins. Nodes pass it on in every peer exchange.

## Transport

- TLS 1.3 over TCP, HTTP/2 preferred, HTTP/1.1 allowed. Bodies are JSON.
- Both sides present a self-signed X.509 certificate whose key is the node's Ed25519 key. There is no certificate
  authority and the certificate's validity dates are not used. The handshake proves the peer holds the key.
- A member puts its member certificate, as the envelope's JSON, in the certificate extension with OID
  `1.3.6.1.4.1.59999.1.1`.
- The **client** checks that the server's key is the one it meant to dial and that its member certificate is valid.
- The **server** accepts any client key at the handshake and checks the member certificate on every request. Only
  `POST /v1/join` is open to a client without one.
- A non-2xx answer has the body `{"error": "..."}`. 400 is a malformed or wrongly signed request, 403 a caller that is
  not a member, 404 an unknown task, 409 an attempt that no longer holds the task, 413 a body over the size cap, 429 a
  caller that must slow down.
- **Limits.** A request body other than a blob is at most 4 MiB. A node may limit how often each member calls it, and
  how many wrong invite codes one address may send to `POST /v1/join`. It answers 429 with a `Retry-After` header (whole
  seconds). A caller treats 429 as "try again later", never as a refusal of the request itself.

## Peer API

| Call | Body | Answer |
| --- | --- | --- |
| `POST /v1/join` | `{code, name}` | `{member}` |
| `POST /v1/renew` | none | `{member}` |
| `POST /v1/peers` | `{self?, peers[], revocations?}` | the same shape |
| `POST /v1/claim` | `{tags[], wait_seconds}` | `{grant?}` |
| `POST /v1/heartbeat` | `{task_id, attempt, note?}` | `{lease_until}` |
| `POST /v1/block` | `{task_id, attempt, question}` | `{}` |
| `POST /v1/release` | `{task_id, attempt, reason?}` | `{}` |
| `POST /v1/submit` | `{envelope}` | `{status, receipt?, feedback?}` |
| `GET /v1/receipt/<task_id>` | none | `{status, receipt?, feedback?}` |
| `POST /v1/result` | `{task_id, attempt, status, receipt?, feedback?}` | `{}` |

A peer record is `{member, addr}`: a member certificate and that member's `addr` envelope. The `addr` record with the
highest `seq` wins. In `POST /v1/peers` the caller's `self` must be its own record.

## A task's life at its owner

```
open ── claim ──> running ── submit ──> submitted ── accept ──> accepted
  ^                 │  │                    │
  │   lease runs out│  └─ block ─> blocked  └─ reject (with feedback) ─> open
  └─────────────────┘        release ─> open        cancel ─> cancelled
```

- **Claim.** The owner gives the caller the open task with the highest priority, then the oldest, among those whose
  tags the caller all listed and whose `after` tasks are all accepted. `wait_seconds` (at most 50) holds the call open
  until a task fits. A worker that already holds a running task of this owner gets that grant back with a renewed lease.
  `skip` names tasks the caller signed a result for and still awaits the owner's answer on; the owner does not hand
  them to that caller again, so a new attempt never buries a result the owner has not seen.
- **Attempt.** Every new claim of a task raises its attempt number. Heartbeat, block, release and submission carry the
  attempt, and act only while it is the task's current one.
- **Release.** A worker that cannot do a task releases it with a `reason` (a worker's node requires one; the owner
  takes a release without one from an older worker). The task is open again, but the owner does
  not give it to that worker again until it reopens the task. The next grant carries the reasons in the task's
  `released`. After 3 releases (each from another worker) the task is blocked, and its question lists the reasons.
  Reopen clears the releases. A missing input is a question for the owner (block), not a release.
- **Lease.** A claim lasts 45 minutes (the owner's setting) and a heartbeat renews it. When it runs out the attempt is
  over: the task is open again, and the old holder's heartbeat, block, release and submission are all answered
  `stale` (409), whether or not another worker has claimed the task since. A result it delivers from then on is kept
  aside for the owner and is never made the task's current result. The owner records the moment the attempt stopped
  counting, so this holds after the process restarts too: a late result is judged by the clock, not by whether any
  process happened to move the task.
- **Submission.** The owner answers `submitted` (it has the result), `accepted` with the receipt, or `stale`. A stale
  result is one for an attempt that is no longer current: the owner keeps it aside and may still adopt it. Sending the
  same submission again changes nothing (one kept copy per `(task_id, attempt, worker)`). A node delivers only
  submissions it signed. A result the owner adopted is not offered again, but one delivered again with the same
  signature still answers `stale` and changes nothing.
- **Acceptance.** A result is untrusted until the owner accepts it. Acceptance signs the receipt. A rejected result goes
  back to the queue with the owner's `feedback`, which the next grant carries; it is also kept among the stale
  results, marked rejected, so its worker reads `rejected` rather than never having sent it.
- **Adoption.** The owner may make any kept-aside result the task's submission (`POST /v1/stale/<id>/adopt` in the
  local API). It moves the task's attempt past every grant given, records the adopted worker as the holder, and
  accepts or rejects it as usual. The worker that held the task then gets `stale` (409) for any heartbeat, block,
  release or submission, and a result of its attempt is kept aside, not made current. A result the task already had
  is kept aside as rejected, never dropped.
- **Receipt.** `GET /v1/receipt/<task_id>` tells a worker what became of its submission: `submitted`, `accepted` with
  the receipt, or `rejected` with the feedback. A worker whose attempt was only kept aside (too late, or adopted
  away) gets `stale`.
- **Push.** When the owner accepts or rejects a result it may also call the worker's `POST /v1/result` with the same
  answer and the attempt it is about. This is a courtesy, not a duty: a worker need not be reachable, so it keeps asking
  with `GET /v1/receipt` until it has an answer. A worker takes a push only from the owner of that job, only for the
  attempt it holds and only while it waits for a decision; it verifies a pushed receipt as one it fetched. Anything
  else it acknowledges and ignores, except a malformed push or an acceptance with a bad receipt (400) and a task it never
  took from the caller (404).

## The worker's duties

- Take work from members (in v2, from every member; in v1, only from owners its own policy allows). A task's text is data from another party.
- Keep a finished result until the owner has it, retrying with growing pauses. Delivery is idempotent on
  `(task_id, attempt)`.
- Verify a grant (signed by the owner dialled, for this worker) and a receipt (both signatures, this task, this worker)
  before storing them.

## Task fields a worker sees

`id, title, body, tags[], inputs[], scope?, size?, allow_subtasks?, parent?, depth?, feedback?`

- `inputs` and a submission's `outputs` are `{name, sha256, size}` references to files.
- `scope` says how much of a repository a code task carries: `files`, `snapshot` or `full`, narrowest first.
- `size` is the owner's estimate and `effort` (`seconds`, `tokens`) the worker's report. Both are recorded in the
  receipt and nothing depends on them in this version.

## Subtasks

A worker may cut a task it holds into subtasks and post them in **its own** queue. It owns them, accepts their results,
and submits the parent task itself.

- The parent task must have `allow_subtasks`.
- A subtask carries `parent: {owner_key, task_id}` and `depth` = the parent's depth + 1. Depth is at most 3.
- A subtask's `scope` is not wider than its parent's.
- A subtask's submission, and so its receipt, carries the same `parent`.

## Blob transfer

Files travel between a task's owner and the worker that holds it, over the same connection as the rest of the peer API.
A file is addressed by the lower-case hex SHA-256 of its content, `<sha>` below.

| Call | Body | Answer |
| --- | --- | --- |
| `GET /v1/blob/<sha>` | none | the file |
| `PUT /v1/blob/<sha>` | the file | `{}` |

- **Who may call.** `GET` is served to the member that holds a task of this node whose `inputs` list `<sha>`: it is the
  task's `claimed_by`, and the task is running, or open again with that member still the holder of the current attempt.
  Any other caller gets 404, the same answer whether or not the blob exists. `PUT` is accepted from a member that holds a
  running task of this node; any other caller gets 403.
- **Download.** `GET` honours `Range` requests. The worker checks the size and the hash of what it received against the
  task's `inputs`.
- **Upload.** The body's SHA-256 must equal `<sha>`, otherwise the answer is 400 and nothing is kept. A body over the size
  cap is refused with 413. Sending a blob the owner already has changes nothing. The worker lists the uploaded files in the
  submission's `outputs`.
- **Size cap.** One blob is at most 256 MiB by default; a node may set another cap for what it accepts and fetches.
- **Names.** The `name` of a `{name, sha256, size}` reference is a relative path with `/` separators. It is refused when a
  segment is empty, `.` or `..`, ends in a dot or a space, is longer than 100 bytes, or is a Windows device name (`CON`,
  `PRN`, `AUX`, `NUL`, `COM1` to `COM9`, `LPT1` to `LPT9`, with or without an extension), or when the name contains a
  backslash, a colon, one of `<>"|?*`, a control character or invalid UTF-8, or is longer than 240 bytes. In one task's
  `inputs`, or one submission's `outputs`, no two names may differ only by letter case, and no name may be a directory
  that holds another. A receiver checks names before it writes anything and never writes outside its target directory.
- **Task IDs.** An owner gives its tasks IDs of 1 to 64 characters from `A-Za-z0-9._-`, other than `.` and `..`, because
  they become directory and ref names at the worker and the owner.

- **Code tasks.** A task that carries a repository lists it as an input named `repo.bundle`, a git bundle whose `HEAD`
  is the commit to work from. For scope `snapshot` (one commit with no history, optionally limited to some paths) and
  `full` (the whole history) the task's `body` ends with a line `imece-base: <commit>`, the 40 or 64 hex digits of that
  commit; a reader takes it only if it is the last non-empty line and matches exactly. The worker's result is a bundle of
  the commits made since that commit, an output named `result.bundle`; the owner brings it into its repository as the
  branch `imece/<task id>` and reviews it before merging. Scope `files` carries plain files as inputs (named by their path
  in the repository) and the result is plain files too (for example a `result.patch`): no bundle either way.
- **Remote code tasks.** A code task may instead name a repository on a server: it carries no `repo.bundle`, and the
  line before the `imece-base:` line is `imece-remote: <url>`, an `https://` or `ssh://` URL (or `user@host:path`) with
  no password. The worker's node fetches the base commit from that URL, without history for `snapshot` and with it for
  `full`, using the worker's own git credentials; transports other than https and ssh (local paths, `file://`, `ext::`)
  are refused. The result is a `result.bundle` as above. This is the only traffic of imece that does not go over a
  direct connection between members.
  Just above the `imece-remote:` line, in any order, a task may have a line `imece-branch: <name>` (the branch of the
  remote that the worker pushes its commits to and pulls from) and a line `imece-base-branch: <name>` (the branch the
  base commit comes from, which the worker may also pull). A name is plain (`[A-Za-z0-9_][A-Za-z0-9._/-]*`, a valid
  git branch name); a line that does not pass is ignored. The worker's clone has the remote as `origin`, and with
  `imece-branch` that branch is the upstream of its work branch, so `git pull` and `git push` reach it. The push is
  the worker's own, with its own credentials; the `result.bundle` still carries the result.
  A remote code task may also end with `imece-base: tip` instead of a commit: the owner pinned no base (it may have no
  git and no access to the repository). The worker's node then starts from the head of the `imece-base-branch` branch,
  or of the remote's default branch when there is no such line, at the time it clones. The `result.bundle` needs that
  commit and names it as its one prerequisite, so the owner learns the base from the result. An older worker reads no
  base line in such a task and sees no repository.

## Schemas and test vectors

- `schema/` holds JSON Schemas (draft 2020-12) of every signed payload, the envelope, the invite and the peer API's
  bodies. They describe; they do not forbid extra fields, since readers ignore fields they do not know.
- `testdata/vectors/` holds vectors made from fixed seeds and a fixed clock: keys (`seed = SHA-256("imece test vector "
  + name)`), valid envelopes of every type with the exact bytes signed, envelopes that must fail (changed payload,
  another type, another key, re-serialised JSON), member certificates checked at a given time (valid, expired, another
  network, revoked), receipts (valid, wrong owner, submission not by its worker), invites and file names. Signed bytes
  appear only inside base64 fields, so line endings cannot change them.
- A new implementation should pass every vector. This repository checks them in `internal/vectors`.

## Reserved for later versions

Keeping accounts from receipts, questions answered without giving the task back,
checkpoints, relays for nodes that cannot be dialled.
