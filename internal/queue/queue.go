// Package queue is the owner's side of the protocol: the tasks a node gives
// out, who holds each one, and what came back. Its node is its only writer.
package queue

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/store"
)

// Task statuses.
const (
	Open      = "open"
	Running   = "running"
	Submitted = "submitted"
	Accepted  = "accepted"
	Blocked   = "blocked"
	Cancelled = "cancelled"
)

// DefaultLease is how long a claim lasts without a heartbeat.
const DefaultLease = 45 * time.Minute

// MaxReleases is how many workers may release a task before the queue blocks
// it and asks the owner to correct it. A task is never given again to a
// worker that released it, so each release is from another worker.
const MaxReleases = 3

// Errors a caller can tell apart.
var (
	ErrNotFound = errors.New("queue: no such task")
	ErrStale    = errors.New("queue: the task is no longer held by this attempt")
	ErrState    = errors.New("queue: the task is not in a state that allows this")
	ErrInvalid  = errors.New("queue: invalid task")
)

// Task is a row of the queue.
type Task struct {
	proto.TaskSpec
	Deps       []string           `json:"after"`
	Priority   int                `json:"priority"`
	Status     string             `json:"status"`
	ClaimedBy  identity.PublicKey `json:"claimed_by,omitempty"`
	Attempt    int                `json:"attempt"`
	LeaseUntil int64              `json:"lease_until,omitempty"`
	ClaimedAt  int64              `json:"claimed_at,omitempty"`
	// SubmittedAt is the time the current attempt stopped counting (0 while
	// it still counts): the lease ran out, or the owner took the task away.
	// A result delivered for that attempt from then on is kept aside.
	SubmittedAt int64              `json:"submitted_at,omitempty"`
	Note        string             `json:"note,omitempty"`
	Question    string             `json:"question,omitempty"`
	Submission  *identity.Envelope `json:"submission,omitempty"`
	Releases    []Release          `json:"releases,omitempty"`
	CreatedAt   int64              `json:"created_at"`
	UpdatedAt   int64              `json:"updated_at"`
}

// Release is a worker that handed the task back unfinished since it was
// posted or last reopened, and its reason.
type Release struct {
	Worker identity.PublicKey `json:"worker"`
	Reason string             `json:"reason"`
	At     int64              `json:"at"`
}

// StaleResult is a result that was kept aside: one that arrived for an
// attempt that was no longer current, or one the owner sent back. It is kept
// so the owner can still adopt it.
type StaleResult struct {
	ID         int64              `json:"id"`
	TaskID     string             `json:"task_id"`
	Attempt    int                `json:"attempt"`
	Worker     identity.PublicKey `json:"worker"`
	Submission identity.Envelope  `json:"submission"`
	Verdict    string             `json:"verdict"` // "stale" or "rejected"
	At         int64              `json:"at"`
}

// Verdicts of a kept-aside result. A row with 'adopted' is the task's current
// result and is no longer offered; it stays so that a repeated delivery of
// the same result changes nothing.
const (
	VerdictStale    = "stale"
	VerdictRejected = "rejected"
	VerdictAdopted  = "adopted"
)

// Queue serialises every change to the tasks table.
type Queue struct {
	db    *sql.DB
	key   *identity.Key
	now   func() time.Time
	lease time.Duration

	mu   sync.Mutex
	wake chan struct{}
}

// New builds the queue of the node that holds key.
func New(db *sql.DB, key *identity.Key, now func() time.Time, lease time.Duration) *Queue {
	if lease <= 0 {
		lease = DefaultLease
	}
	return &Queue{db: db, key: key, now: now, lease: lease, wake: make(chan struct{})}
}

const cols = `id,title,body,tags,deps,priority,inputs,scope,size,allow_subtasks,parent_owner,parent_task,` +
	`depth,feedback,status,claimed_by,attempt,lease_until,claimed_at,submitted_at,note,question,submission,created_at,updated_at`

type scanner interface{ Scan(...any) error }

func scan(r scanner) (Task, error) {
	var t Task
	var tags, deps, inputs, sub string
	var pOwner identity.PublicKey
	var pTask string
	var allow int
	err := r.Scan(&t.ID, &t.Title, &t.Body, &tags, &deps, &t.Priority, &inputs, &t.Scope, &t.Size, &allow,
		&pOwner, &pTask, &t.Depth, &t.Feedback, &t.Status, &t.ClaimedBy, &t.Attempt, &t.LeaseUntil,
		&t.ClaimedAt, &t.SubmittedAt, &t.Note, &t.Question, &sub, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return t, err
	}
	t.AllowSubtasks = allow != 0
	if pTask != "" {
		t.Parent = &proto.Parent{OwnerKey: pOwner, TaskID: pTask}
	}
	for _, f := range []struct {
		raw string
		dst any
	}{{tags, &t.Tags}, {deps, &t.Deps}, {inputs, &t.Inputs}} {
		if err := json.Unmarshal([]byte(f.raw), f.dst); err != nil {
			return t, err
		}
	}
	if sub != "" {
		t.Submission = new(identity.Envelope)
		if err := json.Unmarshal([]byte(sub), t.Submission); err != nil {
			return t, err
		}
	}
	return t, nil
}

func (q *Queue) get(id string) (Task, error) {
	t, err := scan(q.db.QueryRow(`SELECT `+cols+` FROM tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	t.Releases, err = q.releases(id)
	return t, err
}

// releases lists the workers that released a task, oldest first.
func (q *Queue) releases(id string) ([]Release, error) {
	rows, err := q.db.Query(`SELECT worker, reason, at FROM releases WHERE task_id=? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		var r Release
		if err := rows.Scan(&r.Worker, &r.Reason, &r.At); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// releasedBy tells if the worker released the task.
func (t Task) releasedBy(worker identity.PublicKey) bool {
	for _, r := range t.Releases {
		if r.Worker == worker {
			return true
		}
	}
	return false
}

func (q *Queue) list(where string, args ...any) ([]Task, error) {
	rows, err := q.db.Query(`SELECT `+cols+` FROM tasks WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		if out[i].Releases, err = q.releases(out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *Queue) event(kind, task string, peer identity.PublicKey, detail string) {
	store.Event(q.db, q.now().Unix(), kind, task, string(peer), detail)
}

// notify wakes every waiting claim. The caller holds mu.
func (q *Queue) notify() {
	close(q.wake)
	q.wake = make(chan struct{})
}

// Get returns one task. A lease that ran out is applied first, so a task the
// owner asks about is in the state the clock says, not one left by the last
// write: after a restart or a pause, "running" becomes "open" here.
func (q *Queue) Get(id string) (Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(q.now().Unix())
	return q.get(id)
}

// List returns every task, newest first. Leases that ran out while this node
// was away are moved to the queue first, so a reopen or a claim after a
// restart sees the state the clock says, not the one the last process left.
func (q *Queue) List() ([]Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(q.now().Unix())
	return q.list(`1=1 ORDER BY created_at DESC, seq DESC`)
}

// NewTask is what an owner supplies to post a task.
type NewTask struct {
	proto.TaskSpec
	Deps     []string `json:"after"`
	Priority int      `json:"priority"`
}

func jsonList[T any](v []T) string {
	if v == nil {
		v = []T{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// validID is the form of a task ID: it becomes a directory and a ref name.
var validID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidTaskID checks the form of a task ID.
func ValidTaskID(id string) error {
	if !validID.MatchString(id) || id == "." || id == ".." {
		return fmt.Errorf("%w: a task ID is 1 to 64 letters, digits, dots, dashes or underscores, not . or ..", ErrInvalid)
	}
	return nil
}

// HeldBy lists the tasks this worker holds now: running with it as the
// holder of the current attempt. An attempt whose lease ran out is no longer
// held, even if nobody else has claimed the task yet.
func (q *Queue) HeldBy(worker identity.PublicKey) ([]Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(q.now().Unix())
	return q.list(`claimed_by=? AND status=? AND submitted_at=0`, worker, Running)
}

// Post adds a task to the queue. An empty ID gets a random one.
func (q *Queue) Post(n NewTask) (Task, error) {
	if n.Title == "" {
		return Task{}, fmt.Errorf("%w: a title is required", ErrInvalid)
	}
	if proto.ScopeRank(n.Scope) < 0 {
		return Task{}, fmt.Errorf("%w: unknown scope %q", ErrInvalid, n.Scope)
	}
	if n.Depth < 0 || n.Depth > proto.MaxDepth {
		return Task{}, fmt.Errorf("%w: subtasks go at most %d deep", ErrInvalid, proto.MaxDepth)
	}
	if (n.Parent == nil) != (n.Depth == 0) {
		return Task{}, fmt.Errorf("%w: depth and parent must be set together", ErrInvalid)
	}
	if n.ID == "" {
		var b [6]byte
		if _, err := rand.Read(b[:]); err != nil {
			return Task{}, err
		}
		n.ID = hex.EncodeToString(b[:])
	} else if err := ValidTaskID(n.ID); err != nil {
		return Task{}, err
	}
	var pOwner identity.PublicKey
	var pTask string
	if n.Parent != nil {
		pOwner, pTask = n.Parent.OwnerKey, n.Parent.TaskID
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	_, err := q.db.Exec(`INSERT INTO tasks (id,title,body,tags,deps,priority,inputs,scope,size,allow_subtasks,
		parent_owner,parent_task,depth,status,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		n.ID, n.Title, n.Body, jsonList(n.Tags), jsonList(n.Deps), n.Priority, jsonList(n.Inputs), n.Scope, n.Size,
		n.AllowSubtasks, pOwner, pTask, n.Depth, Open, now, now)
	if err != nil {
		return Task{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	q.event("posted", n.ID, "", n.Title)
	q.notify()
	return q.get(n.ID)
}

// expire returns tasks whose lease ran out to the queue. Two things are kept
// so that the owner still decides what the late holder's work is worth:
// claimed_by stays, so the old holder's heartbeat or submission is told it is
// stale (it never wins the task back by being late); and submitted_at marks
// the moment the attempt stopped counting, so a result delivered after it is
// kept aside even if nobody else has claimed the task yet. A claim of another
// worker clears both. The caller holds mu.
func (q *Queue) expire(now int64) {
	late, err := q.list(`status=? AND lease_until<?`, Running, now)
	if err != nil || len(late) == 0 {
		return
	}
	for _, t := range late {
		_, _ = q.db.Exec(`UPDATE tasks SET status=?, submitted_at=?, updated_at=? WHERE id=?`, Open, now, now, t.ID)
		q.event("expired", t.ID, t.ClaimedBy, "")
	}
	q.notify()
}

func subset(need, have []string) bool {
	for _, n := range need {
		found := false
		for _, h := range have {
			if n == h {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (q *Queue) depsDone(deps []string) bool {
	for _, d := range deps {
		t, err := q.get(d)
		if err != nil || t.Status != Accepted {
			return false
		}
	}
	return true
}

func (q *Queue) grant(t Task) (*identity.Envelope, error) {
	for _, r := range t.Releases {
		t.Released = append(t.Released, reasonText(r.Reason))
	}
	env, err := q.key.Seal(proto.TypeGrant, proto.Grant{
		V: 1, Task: t.TaskSpec, Attempt: t.Attempt, OwnerKey: q.key.Public(), WorkerKey: t.ClaimedBy,
		ClaimedAt: t.ClaimedAt, LeaseUntil: t.LeaseUntil,
	})
	if err != nil {
		return nil, err
	}
	return &env, nil
}

// Claim gives the worker the best task it can do, or nil. A worker that
// already holds a running task gets that task back with a renewed lease, so a
// lost answer costs nothing. skip names tasks the worker's own result still
// waits on at this owner: they are not handed to it again.
func (q *Queue) Claim(worker identity.PublicKey, tags, skip []string) (*identity.Envelope, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	lease := now + int64(q.lease.Seconds())
	q.expire(now)

	held, err := q.list(`status=? AND claimed_by=? LIMIT 1`, Running, worker)
	if err != nil {
		return nil, err
	}
	if len(held) == 1 {
		t := held[0]
		if _, err := q.db.Exec(`UPDATE tasks SET lease_until=?, updated_at=? WHERE id=?`, lease, now, t.ID); err != nil {
			return nil, err
		}
		t.LeaseUntil = lease
		return q.grant(t)
	}

	open, err := q.list(`status=? ORDER BY priority DESC, created_at, seq`, Open)
	if err != nil {
		return nil, err
	}
	for _, t := range open {
		if !subset(t.Tags, tags) || t.releasedBy(worker) || !q.depsDone(t.Deps) || slices.Contains(skip, t.ID) {
			continue
		}
		t.Attempt++
		t.ClaimedBy, t.ClaimedAt, t.LeaseUntil = worker, now, lease
		// The new attempt is the one that counts now: the old holder is no
		// longer recorded, the mark that ends an expired attempt is cleared,
		// and any result it delivered after that mark was kept aside.
		if _, err := q.db.Exec(`UPDATE tasks SET status=?, claimed_by=?, attempt=?, claimed_at=?, lease_until=?,
			submitted_at=0, note='', question='', updated_at=? WHERE id=?`,
			Running, worker, t.Attempt, now, lease, now, t.ID); err != nil {
			return nil, err
		}
		q.event("claimed", t.ID, worker, fmt.Sprintf("attempt %d", t.Attempt))
		return q.grant(t)
	}
	return nil, nil
}

// ClaimWait is Claim that waits up to wait for a task to appear. A cancelled
// context takes nothing.
func (q *Queue) ClaimWait(ctx context.Context, worker identity.PublicKey, tags, skip []string, wait time.Duration) (*identity.Envelope, error) {
	deadline := time.Now().Add(wait)
	for {
		q.mu.Lock()
		wake := q.wake
		q.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g, err := q.Claim(worker, tags, skip)
		if g != nil || err != nil {
			return g, err
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, nil
		}
		timer := time.NewTimer(min(remain, 5*time.Second)) // also the pace at which leases are checked
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// held returns the task if this worker's attempt may still act on it. Only a
// running task whose lease has not run out counts: once the lease runs out,
// the attempt is over and the worker that held it may not renew it, hand it
// back or submit it — its heartbeat and submission are told they are stale.
func (q *Queue) held(worker identity.PublicKey, id string, attempt int) (Task, error) {
	t, err := q.get(id)
	if err != nil {
		return t, err
	}
	if t.ClaimedBy != worker || t.Attempt != attempt || t.Status != Running || t.SubmittedAt != 0 {
		return t, ErrStale
	}
	return t, nil
}

// Heartbeat renews the lease and records a progress note.
func (q *Queue) Heartbeat(worker identity.PublicKey, id string, attempt int, note string) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	q.expire(now)
	t, err := q.held(worker, id, attempt)
	if err != nil {
		return 0, err
	}
	if note == "" {
		note = t.Note
	}
	lease := now + int64(q.lease.Seconds())
	_, err = q.db.Exec(`UPDATE tasks SET status=?, lease_until=?, note=?, updated_at=? WHERE id=?`, Running, lease, note, now, id)
	return lease, err
}

// Block hands the task back with a question for the owner.
func (q *Queue) Block(worker identity.PublicKey, id string, attempt int, question string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	q.expire(now)
	if _, err := q.held(worker, id, attempt); err != nil {
		return err
	}
	_, err := q.db.Exec(`UPDATE tasks SET status=?, question=?, updated_at=? WHERE id=?`, Blocked, question, now, id)
	q.event("blocked", id, worker, question)
	return err
}

// Release hands the task back unfinished, with the worker's reason. The task
// is open again for other workers, never for this one, until the owner
// reopens it. At MaxReleases releases the task is blocked: the reasons go to
// the owner as its question.
func (q *Queue) Release(worker identity.PublicKey, id string, attempt int, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	q.expire(now)
	if _, err := q.held(worker, id, attempt); err != nil {
		return err
	}
	if _, err := q.db.Exec(`INSERT INTO releases (task_id, worker, reason, at) VALUES (?,?,?,?)
		ON CONFLICT(task_id, worker) DO UPDATE SET reason=excluded.reason, at=excluded.at`,
		id, worker, reason, now); err != nil {
		return err
	}
	q.event("released", id, worker, reason)
	rel, err := q.releases(id)
	if err != nil {
		return err
	}
	if len(rel) >= MaxReleases {
		_, err = q.db.Exec(`UPDATE tasks SET status=?, claimed_by='', submitted_at=?, question=?, updated_at=? WHERE id=?`,
			Blocked, now, releaseQuestion(rel), now, id)
		q.event("blocked", id, worker, fmt.Sprintf("released %d times", len(rel)))
		return err
	}
	_, err = q.db.Exec(`UPDATE tasks SET status=?, claimed_by='', submitted_at=?, updated_at=? WHERE id=?`, Open, now, now, id)
	q.notify()
	return err
}

// reasonText is a release reason as it is shown; an older worker sends none.
func reasonText(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "(no reason given)"
	}
	return reason
}

// releaseQuestion is the question of a task that too many workers released.
func releaseQuestion(rel []Release) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d workers released this task unfinished. Correct the task and reopen it, or cancel it. Their reasons:", len(rel))
	for _, r := range rel {
		b.WriteString("\n- " + reasonText(r.Reason))
	}
	return b.String()
}

// Submit takes a worker's signed result. The answer is a proto.Result*
// status: a result for an attempt that is no longer current is kept aside and
// reported as stale, never dropped. Repeating a submission changes nothing.
func (q *Queue) Submit(env identity.Envelope) (string, error) {
	var s proto.Submission
	if err := env.Open(proto.TypeSubmission, &s); err != nil {
		return "", err
	}
	if s.WorkerKey != env.Key || s.OwnerKey != q.key.Public() {
		return "", fmt.Errorf("%w: submission keys do not match", ErrInvalid)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now().Unix()
	// Let a lease that ran out close its attempt before this submission is
	// judged: a result that comes after its lease is stale, not current.
	q.expire(now)
	t, err := q.get(s.TaskID)
	if err != nil {
		return "", err
	}
	current := t.ClaimedBy == s.WorkerKey && t.Attempt == s.Attempt
	late := t.SubmittedAt != 0 // the attempt stopped counting: the result came too late
	switch {
	case current && t.Status == Running && !late:
		_, err = q.db.Exec(`UPDATE tasks SET status=?, submission=?, updated_at=? WHERE id=?`, Submitted, string(raw), now, t.ID)
		q.event("submitted", t.ID, s.WorkerKey, s.Summary)
		return proto.ResultSubmitted, err
	case current && t.Status == Submitted && !late:
		return proto.ResultSubmitted, nil
	case current && t.Status == Accepted && !late:
		return proto.ResultAccepted, nil
	}
	// Not the current attempt: keep the result aside. A row that is there
	// already is the same result delivered again, or one the owner has since
	// adopted: either way it is kept once.
	res, err := q.db.Exec(`INSERT INTO stale_results (task_id, attempt, worker, submission, verdict, at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(task_id, attempt, worker) DO NOTHING`,
		t.ID, s.Attempt, s.WorkerKey, string(raw), VerdictStale, now)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		q.event("stale", t.ID, s.WorkerKey, fmt.Sprintf("attempt %d, current %d", s.Attempt, t.Attempt))
	}
	return proto.ResultStale, nil
}

// Accept signs the receipt for a submitted task and closes it.
func (q *Queue) Accept(id string) (identity.Envelope, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.get(id)
	if err != nil {
		return identity.Envelope{}, err
	}
	if t.Status != Submitted || t.Submission == nil {
		return identity.Envelope{}, ErrState
	}
	now := q.now().Unix()
	receipt, err := q.key.Seal(proto.TypeReceipt, proto.Receipt{V: 1, Submission: *t.Submission, AcceptedAt: now, Size: t.Size})
	if err != nil {
		return receipt, err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return receipt, err
	}
	if _, err := q.db.Exec(`INSERT INTO receipts (owner, task_id, worker, envelope, at) VALUES (?,?,?,?,?)
		ON CONFLICT(owner, task_id) DO UPDATE SET worker=excluded.worker, envelope=excluded.envelope, at=excluded.at`,
		q.key.Public(), id, t.ClaimedBy, string(raw), now); err != nil {
		return receipt, err
	}
	if _, err := q.db.Exec(`UPDATE tasks SET status=?, updated_at=? WHERE id=?`, Accepted, now, id); err != nil {
		return receipt, err
	}
	q.event("accepted", id, t.ClaimedBy, "")
	q.notify() // tasks waiting on this one may now be claimable
	return receipt, nil
}

// Reject returns a submitted task to the queue with the owner's reason. The
// rejected result is kept with the stale ones.
func (q *Queue) Reject(id, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.get(id)
	if err != nil {
		return err
	}
	if t.Status != Submitted || t.Submission == nil {
		return ErrState
	}
	now := q.now().Unix()
	raw, _ := json.Marshal(t.Submission)
	// The result goes back with the stale ones, but marked as rejected: the
	// worker is told the owner sent it back, not that it came too late.
	_, _ = q.db.Exec(`INSERT INTO stale_results (task_id, attempt, worker, submission, verdict, at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(task_id, attempt, worker) DO UPDATE SET verdict=excluded.verdict`,
		id, t.Attempt, t.ClaimedBy, string(raw), VerdictRejected, now)
	_, err = q.db.Exec(`UPDATE tasks SET status=?, claimed_by='', submission='', submitted_at=?, feedback=?, updated_at=? WHERE id=?`,
		Open, now, reason, now, id)
	q.event("rejected", id, t.ClaimedBy, reason)
	q.notify()
	return err
}

// Reopen puts a blocked or cancelled task back in the queue; a non-nil body
// replaces the task's text (the owner's answer to a question).
func (q *Queue) Reopen(id string, body *string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.get(id)
	if err != nil {
		return err
	}
	if t.Status != Blocked && t.Status != Cancelled {
		return ErrState
	}
	if body != nil {
		t.Body = *body
	}
	// The owner changed the task, so the workers that released it may take
	// it again, and the count of releases starts again.
	if _, err := q.db.Exec(`DELETE FROM releases WHERE task_id=?`, id); err != nil {
		return err
	}
	now := q.now().Unix()
	_, err = q.db.Exec(`UPDATE tasks SET status=?, claimed_by='', submitted_at=?, body=?, updated_at=? WHERE id=?`,
		Open, now, t.Body, now, id)
	q.event("reopened", id, "", "")
	q.notify()
	return err
}

// Cancel withdraws a task that has not been accepted. A worker that still
// holds it learns so at its next heartbeat.
func (q *Queue) Cancel(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.get(id)
	if err != nil {
		return err
	}
	if t.Status == Accepted {
		return ErrState
	}
	now := q.now().Unix()
	// A cancelled task is closed to everyone: a worker still holding it is
	// told its attempt is stale, whether or not its lease was running out.
	_, err = q.db.Exec(`UPDATE tasks SET status=?, submitted_at=?, updated_at=? WHERE id=?`, Cancelled, now, now, id)
	q.event("cancelled", id, t.ClaimedBy, "")
	return err
}

// StaleResults lists the results kept aside for a task ("" for all).
func (q *Queue) StaleResults(taskID string) ([]StaleResult, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	rows, err := q.db.Query(`SELECT id, task_id, attempt, worker, submission, verdict, at FROM stale_results
		WHERE verdict<>? AND (?='' OR task_id=?) ORDER BY id`, VerdictAdopted, taskID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaleResult{}
	for rows.Next() {
		var s StaleResult
		var raw string
		if err := rows.Scan(&s.ID, &s.TaskID, &s.Attempt, &s.Worker, &raw, &s.Verdict, &s.At); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s.Submission); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AdoptStale makes a kept-aside result the task's submission, taking the task
// from whoever holds it. The owner then accepts or rejects it as usual. The
// adopted row stays (marked adopted) so that a repeated delivery of the same
// result changes nothing, and so the result outlives every attempt of the
// worker that held the task.
func (q *Queue) AdoptStale(staleID int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var taskID, raw, verdict string
	var worker identity.PublicKey
	var attempt int
	err := q.db.QueryRow(`SELECT task_id, attempt, worker, submission, verdict FROM stale_results WHERE id=?`, staleID).
		Scan(&taskID, &attempt, &worker, &raw, &verdict)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if verdict == VerdictAdopted {
		// Adopted once already: nothing left to do, a second adoption is harmless.
		return nil
	}
	t, err := q.get(taskID)
	if err != nil {
		return err
	}
	if t.Status == Accepted || t.Status == Cancelled {
		return ErrState
	}
	now := q.now().Unix()
	// A result that is the task's current submission is replaced: it is kept
	// aside, marked as rejected, so its worker reads that the owner set it
	// aside rather than never sent it.
	if t.Submission != nil {
		old, _ := json.Marshal(t.Submission)
		_, _ = q.db.Exec(`INSERT INTO stale_results (task_id, attempt, worker, submission, verdict, at) VALUES (?,?,?,?,?,?)
			ON CONFLICT(task_id, attempt, worker) DO UPDATE SET verdict=?`,
			taskID, t.Attempt, t.ClaimedBy, string(old), VerdictRejected, now, VerdictRejected)
	}
	// The task's attempt moves past every grant given so far, so the worker
	// that held it is told its attempt is stale, and the old holder is no
	// longer recorded: nobody can now act on the task as its holder. The
	// adopted result stays as the one result of the task.
	if _, err := q.db.Exec(`UPDATE tasks SET status=?, claimed_by=?, attempt=?, submission=?, submitted_at=0,
		lease_until=0, updated_at=? WHERE id=?`,
		Submitted, worker, t.Attempt+1, raw, now, taskID); err != nil {
		return err
	}
	if _, err := q.db.Exec(`UPDATE stale_results SET verdict=? WHERE id=?`, VerdictAdopted, staleID); err != nil {
		return err
	}
	q.event("adopted", taskID, worker, fmt.Sprintf("result of attempt %d", attempt))
	return nil
}

// Result tells a worker what became of the task it submitted.
func (q *Queue) Result(worker identity.PublicKey, id string) (proto.ResultResponse, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, err := q.get(id)
	if err != nil {
		return proto.ResultResponse{}, err
	}
	var raw string
	err = q.db.QueryRow(`SELECT envelope FROM receipts WHERE owner=? AND task_id=? AND worker=?`, q.key.Public(), id, worker).Scan(&raw)
	if err == nil {
		var env identity.Envelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return proto.ResultResponse{}, err
		}
		return proto.ResultResponse{Status: proto.ResultAccepted, Receipt: &env}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return proto.ResultResponse{}, err
	}
	if t.Status == Submitted && t.ClaimedBy == worker {
		return proto.ResultResponse{Status: proto.ResultSubmitted}, nil
	}
	// No receipt and not the task's current result: the results this worker
	// sent for earlier attempts decide the answer. One the owner sent back
	// outranks one that came too late: the latter is merely kept aside.
	var rejected, stale bool
	rows, err := q.db.Query(`SELECT verdict FROM stale_results WHERE task_id=? AND worker=?`, id, worker)
	if err != nil {
		return proto.ResultResponse{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return proto.ResultResponse{}, err
		}
		switch v {
		case VerdictRejected:
			rejected = true
		case VerdictStale, VerdictAdopted:
			stale = true
		}
	}
	if err := rows.Err(); err != nil {
		return proto.ResultResponse{}, err
	}
	switch {
	case rejected:
		return proto.ResultResponse{Status: proto.ResultRejected, Feedback: t.Feedback}, nil
	case stale:
		return proto.ResultResponse{Status: proto.ResultStale}, nil
	}
	return proto.ResultResponse{}, ErrNotFound // this worker never submitted the task
}
