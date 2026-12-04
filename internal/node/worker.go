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

func (n *Node) setJob(j Job, status, feedback string, tries int, nextTry int64) {
	_, _ = n.db.Exec(`UPDATE jobs SET status=?, feedback=?, tries=?, next_try=?, updated_at=? WHERE owner=? AND task_id=?`,
		status, feedback, tries, nextTry, n.now().Unix(), j.Owner, j.Grant.Task.ID)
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
		return &js[0], nil
	}
	deadline := time.Now().Add(wait)
	for {
		owners, err := n.owners()
		if err != nil {
			return nil, err
		}
		for _, owner := range owners {
			var resp proto.ClaimResponse
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := n.call(cctx, owner, http.MethodPost, "/v1/claim", proto.ClaimRequest{Tags: tags}, &resp)
			cancel()
			if err != nil || resp.Grant == nil {
				continue
			}
			job, err := n.take(owner, *resp.Grant)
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
func (n *Node) take(owner identity.PublicKey, env identity.Envelope) (*Job, error) {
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
// delivered now if the owner is reachable and retried until it is.
func (n *Node) Submit(ctx context.Context, owner identity.PublicKey, taskID string, res Result) (*Job, error) {
	j, err := n.runningJob(owner, taskID)
	if err != nil {
		return nil, err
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
	if _, err := n.db.Exec(`UPDATE jobs SET status=?, submission=?, tries=0, next_try=0, updated_at=? WHERE owner=? AND task_id=?`,
		JobOutbox, string(raw), now, owner, taskID); err != nil {
		return nil, err
	}
	n.Flush(ctx)
	js, err := n.jobs(`owner=? AND task_id=?`, owner, taskID)
	if err != nil || len(js) == 0 {
		return nil, errors.Join(err, sql.ErrNoRows)
	}
	return &js[0], nil
}

// backoff is the pause before try number tries+1, in seconds.
func backoff(tries int) int64 { return min(int64(5)<<min(tries, 10), 600) }

// Flush delivers the results that are due and asks the owners of delivered
// results for their decision.
func (n *Node) Flush(ctx context.Context) {
	due, err := n.jobs(`status IN (?, ?) AND next_try<=? ORDER BY updated_at`, JobOutbox, JobDelivered, n.now().Unix())
	if err != nil {
		return
	}
	for _, j := range due {
		var resp proto.ResultResponse
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if j.Status == JobOutbox {
			var env identity.Envelope
			if err = json.Unmarshal([]byte(j.submission), &env); err == nil {
				err = n.call(cctx, j.Owner, http.MethodPost, "/v1/submit", proto.SubmitRequest{Envelope: env}, &resp)
			}
		} else {
			err = n.call(cctx, j.Owner, http.MethodGet, "/v1/receipt/"+j.Grant.Task.ID, nil, &resp)
		}
		cancel()
		n.settle(j, resp, err)
	}
}

// settle applies an owner's answer to a job.
func (n *Node) settle(j Job, resp proto.ResultResponse, err error) {
	now := n.now().Unix()
	var remote *RemoteError
	switch {
	case errors.As(err, &remote) && (remote.Status == http.StatusBadRequest || remote.Status == http.StatusNotFound):
		n.setJob(j, JobFailed, remote.Msg, j.tries, 0) // the owner will never take it; any other refusal is retried
	case err != nil: // unreachable owner: the result stays where it is
		n.setJob(j, j.Status, err.Error(), j.tries+1, now+backoff(j.tries))
	case resp.Status == proto.ResultSubmitted:
		tries := 0
		if j.Status == JobDelivered {
			tries = j.tries + 1
		}
		n.setJob(j, JobDelivered, "", tries, now+backoff(tries))
	case resp.Status == proto.ResultRejected:
		n.setJob(j, JobRejected, resp.Feedback, 0, 0)
	case resp.Status == proto.ResultStale:
		n.setJob(j, JobStale, "", 0, 0)
	case resp.Status == proto.ResultAccepted && resp.Receipt != nil:
		if err := n.keepReceipt(j, *resp.Receipt); err != nil {
			n.setJob(j, JobDelivered, err.Error(), j.tries+1, now+backoff(j.tries))
			return
		}
		n.setJob(j, JobAccepted, "", 0, 0)
	}
}

// keepReceipt verifies a receipt for one of this node's jobs and stores it.
func (n *Node) keepReceipt(j Job, env identity.Envelope) error {
	_, s, err := proto.OpenReceipt(env)
	if err != nil {
		return err
	}
	if env.Key != j.Owner || s.WorkerKey != n.key.Public() || s.TaskID != j.Grant.Task.ID {
		return errors.New("node: the receipt is not for this job")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	now := n.now().Unix()
	_, err = n.db.Exec(`INSERT INTO receipts (owner, task_id, worker, envelope, at) VALUES (?,?,?,?,?)
		ON CONFLICT(owner, task_id) DO UPDATE SET worker=excluded.worker, envelope=excluded.envelope, at=excluded.at`,
		j.Owner, s.TaskID, n.key.Public(), string(raw), now)
	store.Event(n.db, now, "receipt", s.TaskID, string(j.Owner), "")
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
