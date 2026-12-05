package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/store"
)

// Job statuses: the worker's view of a task it took.
const (
	JobRunning   = "running"
	JobOutbox    = "outbox"    // finished; the result is waiting to reach the owner
	JobDelivered = "delivered" // the owner has the result and has not decided
	JobAccepted  = "accepted"
	JobRejected  = "rejected"
	JobStale     = "stale"  // the owner had given the task to someone else
	JobLost      = "lost"   // the owner no longer counts this attempt
	JobFailed    = "failed" // the owner refused the result outright
	JobBlocked   = "blocked"
	JobReleased  = "released"
)

// Errors of the worker side.
var (
	ErrNoJob = errors.New("node: no such running job")
	ErrLost  = errors.New("node: the owner no longer counts this attempt")
)

// Job is a task this node took from another owner.
type Job struct {
	Owner     identity.PublicKey `json:"owner"`
	Grant     proto.Grant        `json:"grant"`
	Status    string             `json:"status"`
	Feedback  string             `json:"feedback,omitempty"`
	UpdatedAt int64              `json:"updated_at"`

	submission string
	tries      int
}

func (n *Node) jobs(where string, args ...any) ([]Job, error) {
	rows, err := n.db.Query(`SELECT owner, grant_env, status, submission, feedback, tries, updated_at FROM jobs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var j Job
		var raw string
		if err := rows.Scan(&j.Owner, &raw, &j.Status, &j.submission, &j.Feedback, &j.tries, &j.UpdatedAt); err != nil {
			return nil, err
		}
		var env identity.Envelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil, err
		}
		if err := env.Open(proto.TypeGrant, &j.Grant); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Jobs lists every job, newest first.
func (n *Node) Jobs() ([]Job, error) { return n.jobs(`1=1 ORDER BY updated_at DESC, seq DESC`) }

func (n *Node) runningJob(owner identity.PublicKey, taskID string) (Job, error) {
	js, err := n.jobs(`owner=? AND task_id=? AND status=?`, owner, taskID, JobRunning)
	if err != nil {
		return Job{}, err
	}
	if len(js) == 0 {
		return Job{}, ErrNoJob
	}
	return js[0], nil
}

// lastJob returns the job row for the task, whatever its status, or ErrNoJob.
// A result may still be owed for an attempt whose job is no longer running;
// the row keeps its grant, which is what a submission is made from.
func (n *Node) lastJob(owner identity.PublicKey, taskID string) (Job, error) {
	js, err := n.jobs(`owner=? AND task_id=? ORDER BY attempt DESC, seq DESC LIMIT 1`, owner, taskID)
	if err != nil {
		return Job{}, err
	}
	if len(js) == 0 {
		return Job{}, ErrNoJob
	}
	return js[0], nil
}

func (n *Node) setJob(j Job, status, feedback string, tries int, nextTry int64) {
	_, _ = n.db.Exec(`UPDATE jobs SET status=?, feedback=?, tries=?, next_try=?, updated_at=?
		WHERE owner=? AND task_id=? AND attempt=?`,
		status, feedback, tries, nextTry, n.now().Unix(), j.Owner, j.Grant.Task.ID, j.Grant.Attempt)
}

// owners are the members this node can take work from now: every member,
// since each one proved the network's secret, that is connected directly.
// Asking one that is offline would hold every call up for the length of a
// dial; the background reconnect brings it back.
func (n *Node) owners() ([]identity.PublicKey, error) {
	peers, err := n.Peers()
	if err != nil {
		return nil, err
	}
	out := []identity.PublicKey{}
	for _, peer := range peers {
		if peer.Conn == ConnDirect {
			out = append(out, peer.NodeKey)
		}
	}
	return out, nil
}

// Next returns the job this node is already doing, or asks the members for
// one, for up to wait. It returns nil when there is no work.
func (n *Node) Next(ctx context.Context, tags []string, wait time.Duration) (*Job, error) {
	if js, err := n.jobs(`status=? ORDER BY updated_at LIMIT 1`, JobRunning); err != nil {
		return nil, err
	} else if len(js) == 1 {
		// A running job that survived a restart may have lost its lease while
		// the node was down. Ask the owner before going on: if its attempt no
		// longer counts, the job is marked lost and the task taken afresh
		// below. If the owner cannot be reached, the job still waits here.
		if _, err := n.Heartbeat(ctx, js[0].Owner, js[0].Grant.Task.ID, ""); err != nil && !errors.Is(err, ErrLost) {
			return &js[0], nil
		}
		if still, err := n.runningJob(js[0].Owner, js[0].Grant.Task.ID); err == nil {
			return &still, nil
		}
		// lost: fall through and claim again
	}
	// A result this node signed and the owner has not answered for still
	// belongs to this node. The claim names the task, and the owner does not
	// hand it over again: a new attempt would bury the result under it.
	skip := func() []string {
		pending, err := n.outRows(`status IN (?, ?)`, outOutbox, outDelivered)
		if err != nil {
			return nil
		}
		seen := map[string]bool{}
		var out []string
		for _, r := range pending {
			if !seen[r.task] {
				seen[r.task] = true
				out = append(out, r.task)
			}
		}
		return out
	}
	deadline := time.Now().Add(wait)
	for {
		owners, err := n.owners()
		if err != nil {
			return nil, err
		}
		settling := skip()
		for _, owner := range owners {
			var resp proto.ClaimResponse
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := n.call(cctx, owner, http.MethodPost, "/v1/claim", proto.ClaimRequest{Tags: tags, Skip: settling}, &resp)
			cancel()
			if err != nil || resp.Grant == nil {
				continue
			}
			job, err := n.take(ctx, owner, *resp.Grant)
			if err != nil {
				store.Event(n.db, n.now().Unix(), "bad-grant", "", string(owner), err.Error())
				continue
			}
			return job, nil
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(remain, 2*time.Second)):
		}
	}
}

// take checks a grant and records the job.
func (n *Node) take(ctx context.Context, owner identity.PublicKey, env identity.Envelope) (*Job, error) {
	var g proto.Grant
	if err := env.Open(proto.TypeGrant, &g); err != nil {
		return nil, err
	}
	if env.Key != owner || g.OwnerKey != owner || g.WorkerKey != n.key.Public() {
		return nil, errors.New("node: the grant is not from this owner to this node")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	now := n.now().Unix()
	// A result of an earlier attempt of this task that the owner has not
	// answered for is still owed. Taking the task again would hide it under
	// the new attempt; the worker waits for that answer first.
	if rows, err := n.outRows(`owner=? AND task_id=? AND status IN (?, ?)`, owner, g.Task.ID, outOutbox, outDelivered); err != nil {
		return nil, err
	} else if len(rows) > 0 {
		if g.Attempt <= rows[0].attempt {
			return nil, fmt.Errorf("the result of an earlier attempt of task %s still waits for its owner's answer", g.Task.ID)
		}
		// The owner has moved on: the earlier attempt no longer counts, and
		// its result will be kept aside when it is delivered.
		n.Flush(ctx)
	}
	n.workMu.Lock() // the sweep of work folders does not remove this job's
	defer n.workMu.Unlock()
	if _, err := n.db.Exec(`INSERT INTO jobs (owner, task_id, attempt, grant_env, status, updated_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(owner, task_id) DO UPDATE SET attempt=excluded.attempt, grant_env=excluded.grant_env,
		status=excluded.status, updated_at=excluded.updated_at, submission='', feedback='', tries=0, next_try=0`,
		owner, g.Task.ID, g.Attempt, string(raw), JobRunning, now); err != nil {
		return nil, err
	}
	store.Event(n.db, now, "took", g.Task.ID, string(owner), g.Task.Title)
	return &Job{Owner: owner, Grant: g, Status: JobRunning, UpdatedAt: now}, nil
}

// lost marks a job whose attempt the owner no longer counts.
func (n *Node) lost(j Job, err error) error {
	var remote *RemoteError
	if errors.As(err, &remote) && (remote.Status == http.StatusConflict || remote.Status == http.StatusNotFound) {
		n.setJob(j, JobLost, remote.Msg, 0, 0)
		// A result of this attempt may still be in the outbox. The owner
		// said this attempt does not count; the true verdict comes from the
		// result itself (stale, or kept aside), so a late result is still
		// delivered and kept, not dropped here.
		return fmt.Errorf("%w: %s", ErrLost, remote.Msg)
	}
	return err
}

// Heartbeat renews the lease of a running job and sends a progress note.
func (n *Node) Heartbeat(ctx context.Context, owner identity.PublicKey, taskID, note string) (int64, error) {
	j, err := n.runningJob(owner, taskID)
	if err != nil {
		return 0, err
	}
	var resp proto.LeaseResponse
	err = n.call(ctx, owner, http.MethodPost, "/v1/heartbeat", proto.TaskRef{TaskID: taskID, Attempt: j.Grant.Attempt, Note: note}, &resp)
	return resp.LeaseUntil, n.lost(j, err)
}

// Block hands a running job back with a question for its owner.
func (n *Node) Block(ctx context.Context, owner identity.PublicKey, taskID, question string) error {
	return n.handBack(ctx, owner, proto.TaskRef{TaskID: taskID, Question: question}, "/v1/block", question, JobBlocked)
}

// Release hands a running job back unfinished, with the reason. The owner
// does not give the task to this node again until it reopens it.
func (n *Node) Release(ctx context.Context, owner identity.PublicKey, taskID, reason string) error {
	return n.handBack(ctx, owner, proto.TaskRef{TaskID: taskID, Reason: reason}, "/v1/release", reason, JobReleased)
}

func (n *Node) handBack(ctx context.Context, owner identity.PublicKey, ref proto.TaskRef, path, text, status string) error {
	j, err := n.runningJob(owner, ref.TaskID)
	if err != nil {
		return err
	}
	ref.Attempt = j.Grant.Attempt
	err = n.call(ctx, owner, http.MethodPost, path, ref, nil)
	if err = n.lost(j, err); err != nil {
		return err
	}
	n.setJob(j, status, text, 0, 0)
	return nil
}

// Result is what a worker hands in.
type Result struct {
	Summary string          `json:"summary"`
	Outputs []proto.BlobRef `json:"outputs"`
	Effort  proto.Effort    `json:"effort"`
}

// Submit signs the result of a running job and puts it in the outbox. It is
// delivered now if the owner is reachable and retried until it is. The signed
// result goes in the outbox table, which is kept apart from the job: taking
// the task again, or a restart, never drops a result the owner has not
// answered for.
//
// A result may come after this node stopped counting the attempt (its lease
// ran out, or the owner already handed the task on). The result is still
// offered: the owner decides whether it counts or is kept aside, and a
// heartbeat that marked the job lost does not throw the work away.
func (n *Node) Submit(ctx context.Context, owner identity.PublicKey, taskID string, res Result) (*Job, error) {
	j, err := n.lastJob(owner, taskID)
	if err != nil {
		return nil, err
	}
	// One result per attempt: a signed result already in the outbox is
	// delivered again, never made anew (its submission is immutable).
	if rows, err := n.outRows(`owner=? AND task_id=? AND attempt=?`, owner, taskID, j.Grant.Attempt); err != nil {
		return nil, err
	} else if len(rows) > 0 {
		n.Flush(ctx)
		n.reflectOutbox(ctx, owner, taskID, j.Grant.Attempt)
		js, err := n.jobs(`owner=? AND task_id=? AND attempt=?`, owner, taskID, j.Grant.Attempt)
		if err != nil || len(js) == 0 {
			return &j, err
		}
		return &js[0], nil
	}
	switch j.Status {
	case JobRunning, JobLost:
	case JobDelivered, JobOutbox, JobAccepted, JobStale:
		// A result was signed for this attempt already; it is not signed again.
		return &j, nil
	default:
		return nil, ErrNoJob
	}
	if res.Outputs == nil {
		res.Outputs = []proto.BlobRef{}
	}
	now := n.now().Unix()
	env, err := n.key.Seal(proto.TypeSubmission, proto.Submission{
		V: 1, TaskID: taskID, Attempt: j.Grant.Attempt, OwnerKey: owner, WorkerKey: n.key.Public(),
		Summary: res.Summary, Outputs: res.Outputs, ClaimedAt: j.Grant.ClaimedAt, SubmittedAt: now,
		Effort: res.Effort, Parent: j.Grant.Task.Parent,
	})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if _, err := n.db.Exec(`INSERT INTO outbox (owner, task_id, attempt, submission, status, updated_at) VALUES (?,?,?,?,?,?)
		ON CONFLICT(owner, task_id, attempt) DO UPDATE SET submission=excluded.submission, status=?, tries=0, next_try=0,
		feedback='', updated_at=excluded.updated_at`,
		owner, taskID, j.Grant.Attempt, string(raw), outOutbox, now, outOutbox); err != nil {
		return nil, err
	}
	// The job shows the result while it waits. Flush and reflectOutbox now
	// move it on to what the owner says.
	_, _ = n.db.Exec(`UPDATE jobs SET status=?, submission=?, feedback='', tries=0, next_try=0, updated_at=?
		WHERE owner=? AND task_id=? AND attempt=?`, JobOutbox, string(raw), now, owner, taskID, j.Grant.Attempt)
	n.Flush(ctx)
	n.reflectOutbox(ctx, owner, taskID, j.Grant.Attempt)
	js, err := n.jobs(`owner=? AND task_id=? AND attempt=?`, owner, taskID, j.Grant.Attempt)
	if err != nil || len(js) == 0 {
		return nil, errors.Join(err, sql.ErrNoRows)
	}
	return &js[0], nil
}

// Outbox statuses: the worker's view of one result it signed.
const (
	outOutbox    = "outbox"    // signed; waiting to reach the owner
	outDelivered = "delivered" // the owner has it and has not decided
	outAccepted  = "accepted"
	outRejected  = "rejected"
	outStale     = "stale" // the attempt no longer counts; the result was kept aside
	outFailed    = "failed"
)

// backoff is the pause before try number tries+1, in seconds.
func backoff(tries int) int64 { return min(int64(5)<<min(tries, 10), 600) }

// outRow is one result in this node's outbox.
type outRow struct {
	owner              identity.PublicKey
	task               string
	attempt            int
	submission         identity.Envelope
	status, feedback   string
	tries              int
	nextTry, updatedAt int64
}

func (n *Node) outRows(where string, args ...any) ([]outRow, error) {
	rows, err := n.db.Query(`SELECT owner, task_id, attempt, submission, status, feedback, tries, next_try, updated_at
		FROM outbox WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []outRow{}
	for rows.Next() {
		var r outRow
		var raw string
		if err := rows.Scan(&r.owner, &r.task, &r.attempt, &raw, &r.status, &r.feedback, &r.tries, &r.nextTry, &r.updatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r.submission); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (n *Node) setOut(r outRow, status, feedback string, tries int, nextTry int64) {
	_, _ = n.db.Exec(`UPDATE outbox SET status=?, feedback=?, tries=?, next_try=?, updated_at=?
		WHERE owner=? AND task_id=? AND attempt=?`,
		status, feedback, tries, nextTry, n.now().Unix(), r.owner, r.task, r.attempt)
}

// reflectOutbox copies an outbox row onto the job row that the worker and the
// answer of the API read, so one task shows one status however the result
// reached the owner. A job row for a later attempt is not touched.
func (n *Node) reflectOutbox(ctx context.Context, owner identity.PublicKey, task string, attempt int) {
	rows, err := n.outRows(`owner=? AND task_id=? AND attempt=?`, owner, task, attempt)
	if err != nil || len(rows) == 0 {
		return
	}
	r := rows[0]
	js, err := n.jobs(`owner=? AND task_id=?`, owner, task)
	if err != nil || len(js) == 0 || js[0].Grant.Attempt != attempt {
		return
	}
	_, _ = n.db.Exec(`UPDATE jobs SET status=?, feedback=?, updated_at=? WHERE owner=? AND task_id=? AND attempt=?`,
		r.status, r.feedback, n.now().Unix(), owner, task, attempt)
}

// Flush delivers the results that are due and asks the owners of delivered
// results for their decision. It works from the outbox, not the jobs: a
// result waits there until the owner answers for its attempt, also across a
// restart and a later attempt of the same task.
func (n *Node) Flush(ctx context.Context) {
	due, err := n.outRows(`status IN (?, ?) AND next_try<=? ORDER BY updated_at`, outOutbox, outDelivered, n.now().Unix())
	if err != nil {
		return
	}
	for _, r := range due {
		var resp proto.ResultResponse
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if r.status == outOutbox {
			err = n.call(cctx, r.owner, http.MethodPost, "/v1/submit", proto.SubmitRequest{Envelope: r.submission}, &resp)
		} else {
			err = n.call(cctx, r.owner, http.MethodGet, "/v1/receipt/"+r.task, nil, &resp)
		}
		cancel()
		n.settleOut(r, resp, err)
	}
}

// settleOut applies an owner's answer to an outbox row.
func (n *Node) settleOut(r outRow, resp proto.ResultResponse, err error) {
	now := n.now().Unix()
	var remote *RemoteError
	switch {
	case errors.As(err, &remote) && (remote.Status == http.StatusBadRequest || remote.Status == http.StatusNotFound):
		n.setOut(r, outFailed, remote.Msg, r.tries, 0) // the owner will never take it; any other refusal is retried
	case err != nil: // unreachable owner: the result stays where it is
		n.setOut(r, r.status, err.Error(), r.tries+1, now+backoff(r.tries))
	case resp.Status == proto.ResultSubmitted:
		tries := 0
		if r.status == outDelivered {
			tries = r.tries + 1
		}
		n.setOut(r, outDelivered, "", tries, now+backoff(tries))
	case resp.Status == proto.ResultRejected:
		n.setOut(r, outRejected, resp.Feedback, 0, 0)
	case resp.Status == proto.ResultStale:
		n.setOut(r, outStale, "", 0, 0)
	case resp.Status == proto.ResultAccepted && resp.Receipt != nil:
		if err := n.keepReceiptRow(r.owner, r.task, *resp.Receipt); err != nil {
			n.setOut(r, outDelivered, err.Error(), r.tries+1, now+backoff(r.tries))
			return
		}
		n.setOut(r, outAccepted, "", 0, 0)
	}
	n.reflectOutbox(context.Background(), r.owner, r.task, r.attempt)
}

// keepReceipt verifies a receipt for one of this node's jobs and stores it.
func (n *Node) keepReceipt(j Job, env identity.Envelope) error {
	return n.keepReceiptRow(j.Owner, j.Grant.Task.ID, env)
}

// keepReceiptRow verifies and stores a receipt for owner's task.
func (n *Node) keepReceiptRow(owner identity.PublicKey, task string, env identity.Envelope) error {
	_, s, err := proto.OpenReceipt(env)
	if err != nil {
		return err
	}
	if env.Key != owner || s.WorkerKey != n.key.Public() || s.TaskID != task {
		return errors.New("node: the receipt is not for this job")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	now := n.now().Unix()
	_, err = n.db.Exec(`INSERT INTO receipts (owner, task_id, worker, envelope, at) VALUES (?,?,?,?,?)
		ON CONFLICT(owner, task_id) DO UPDATE SET worker=excluded.worker, envelope=excluded.envelope, at=excluded.at`,
		owner, s.TaskID, n.key.Public(), string(raw), now)
	store.Event(n.db, now, "receipt", s.TaskID, string(owner), "")
	return err
}

// PostSub cuts a subtask from a job this node is doing and puts it in this
// node's own queue. The parent task must allow it, the depth limit holds, and
// the subtask's scope may not be wider than the parent's.
func (n *Node) PostSub(parentOwner identity.PublicKey, parentTask string, nt queue.NewTask) (queue.Task, error) {
	j, err := n.runningJob(parentOwner, parentTask)
	if err != nil {
		return queue.Task{}, err
	}
	parent := j.Grant.Task
	if !parent.AllowSubtasks {
		return queue.Task{}, fmt.Errorf("%w: the parent task does not allow subtasks", queue.ErrInvalid)
	}
	if proto.ScopeRank(nt.Scope) > proto.ScopeRank(parent.Scope) {
		return queue.Task{}, fmt.Errorf("%w: a subtask's scope may not be wider than its parent's", queue.ErrInvalid)
	}
	nt.Parent = &proto.Parent{OwnerKey: parentOwner, TaskID: parentTask}
	nt.Depth = parent.Depth + 1
	return n.Queue.Post(nt)
}
