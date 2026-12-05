package node

import (
	"fmt"
	"os"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/queue"
)

// Accept accepts the task's current submission after checking that every
// output it names is in this node's blob store with the stated size and has a
// safe name. A submission that names a file the worker never uploaded is
// refused with an error that wraps queue.ErrState and names the file; the task
// stays submitted.
func (n *Node) Accept(taskID string) (identity.Envelope, error) {
	outs, err := n.submittedOutputs(taskID)
	if err != nil {
		return identity.Envelope{}, err
	}
	if err := blob.ValidNames(outs); err != nil {
		return identity.Envelope{}, fmt.Errorf("%w: %v", queue.ErrState, err)
	}
	for _, o := range outs {
		size, err := n.blobs.Stat(o.SHA256)
		switch {
		case err != nil:
			return identity.Envelope{}, fmt.Errorf("%w: output %q of task %s is not on this node (%v)", queue.ErrState, o.Name, taskID, err)
		case size != o.Size:
			return identity.Envelope{}, fmt.Errorf("%w: output %q of task %s is %d bytes here, the submission says %d", queue.ErrState, o.Name, taskID, size, o.Size)
		}
	}
	t, err := n.Queue.Get(taskID)
	if err != nil {
		return identity.Envelope{}, err
	}
	env, err := n.Queue.Accept(taskID)
	if err == nil {
		n.pushResult(t.ClaimedBy, taskID, submissionAttempt(t.Submission))
	}
	return env, err
}

// submissionAttempt is the attempt in a task's current submission: after an
// adoption the task's own attempt has moved past it, and the worker is told
// about the attempt its result was made for.
func submissionAttempt(env *identity.Envelope) int {
	if env == nil {
		return 0
	}
	var s proto.Submission
	if err := env.Open(proto.TypeSubmission, &s); err != nil {
		return 0
	}
	return s.Attempt
}

// Reject sends the task's current submission back to the queue with the
// reason, and tells the worker.
func (n *Node) Reject(taskID, reason string) error {
	t, err := n.Queue.Get(taskID)
	if err != nil {
		return err
	}
	if err := n.Queue.Reject(taskID, reason); err != nil {
		return err
	}
	n.pushResult(t.ClaimedBy, taskID, submissionAttempt(t.Submission))
	return nil
}

// OpenInput opens the input file of a task of this node that has the given
// name. The caller closes it; its Name is the file's path in the blob store,
// which holds the content immutably.
func (n *Node) OpenInput(taskID, name string) (*os.File, error) {
	t, err := n.Queue.Get(taskID)
	if err != nil {
		return nil, err
	}
	for _, in := range t.Inputs {
		if in.Name == name {
			return n.blobs.Open(in.SHA256)
		}
	}
	return nil, blob.ErrNotFound
}
