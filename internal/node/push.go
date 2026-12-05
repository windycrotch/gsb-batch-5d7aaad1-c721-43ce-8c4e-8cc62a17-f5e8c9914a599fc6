package node

import (
	"context"
	"errors"
	"net/http"
	"time"

	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/queue"
)

// pushResult tells a worker at once what became of its submission. It is best
// effort: the protocol does not promise that a worker can be dialled, so the
// worker still asks for the result itself (Flush) and a failed push changes
// nothing. It never delays the caller.
func (n *Node) pushResult(worker identity.PublicKey, taskID string, attempt int) {
	if worker == "" || worker == n.key.Public() {
		return
	}
	res, err := n.Queue.Result(worker, taskID)
	if err != nil || (res.Status != proto.ResultAccepted && res.Status != proto.ResultRejected) {
		return
	}
	n.pushMu.Lock()
	ctx := n.pushCtx
	if ctx == nil || ctx.Err() != nil { // the peer API is not served: nothing may outlive it
		n.pushMu.Unlock()
		return
	}
	n.pushes.Add(1)
	n.pushMu.Unlock()
	go func() {
		defer n.pushes.Done()
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_ = n.call(cctx, worker, http.MethodPost, "/v1/result",
			proto.ResultPush{TaskID: taskID, Attempt: attempt, ResultResponse: res}, nil)
	}()
}

// handleResultPush takes an owner's word about one of this node's jobs. Only
// the owner of the job can be heard: the job is looked up by the caller's key.
func (n *Node) handleResultPush(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var in proto.ResultPush
	if !readJSON(w, r, &in) {
		return
	}
	js, err := n.jobs(`owner=? AND task_id=?`, peer, in.TaskID)
	if err != nil {
		fail(w, err)
		return
	}
	if len(js) == 0 {
		fail(w, queue.ErrNotFound)
		return
	}
	j := js[0]
	// A push about another attempt, or about a result this node does not
	// wait on, is acknowledged and ignored.
	waiting := j.Status == JobDelivered || j.Status == JobOutbox
	if in.Attempt != j.Grant.Attempt || !waiting {
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	switch in.Status {
	case proto.ResultAccepted:
		if in.Receipt == nil {
			fail(w, errors.Join(errBadRequest, errors.New("an accepted result needs its receipt")))
			return
		}
		if err := n.keepReceipt(j, *in.Receipt); err != nil {
			fail(w, errors.Join(errBadRequest, err))
			return
		}
		n.setJob(j, JobAccepted, "", 0, 0)
	case proto.ResultRejected:
		n.setJob(j, JobRejected, in.Feedback, 0, 0)
	default:
		fail(w, errors.Join(errBadRequest, errors.New("only accepted and rejected results are pushed")))
		return
	}
	// Keep the outbox in step with the job: the pushed answer is as final as
	// one fetched later, and Flush must not ask again.
	status, feedback := outAccepted, ""
	if in.Status == proto.ResultRejected {
		status, feedback = outRejected, in.Feedback
	}
	_, _ = n.db.Exec(`UPDATE outbox SET status=?, feedback=?, tries=0, next_try=0, updated_at=?
		WHERE owner=? AND task_id=? AND attempt=?`,
		status, feedback, n.now().Unix(), peer, in.TaskID, in.Attempt)
	writeJSON(w, http.StatusOK, struct{}{})
}
