// Package proto holds the payloads nodes exchange: the task a worker is
// granted, the result it submits and the doubly signed receipt.
package proto

import (
	"errors"

	"imece/internal/identity"
)

// Envelope types.
const (
	TypeGrant      = "grant"
	TypeSubmission = "submission"
	TypeReceipt    = "receipt"
)

// MaxDepth bounds how deep work may be subcontracted.
const MaxDepth = 3

// Scopes of a code task, narrowest first.
const (
	ScopeFiles    = "files"
	ScopeSnapshot = "snapshot"
	ScopeFull     = "full"
)

// ScopeRank orders scopes; a subtask may not be wider than its parent.
func ScopeRank(scope string) int {
	switch scope {
	case "":
		return 0
	case ScopeFiles:
		return 1
	case ScopeSnapshot:
		return 2
	case ScopeFull:
		return 3
	}
	return -1
}

// BlobRef names a file by content.
type BlobRef struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Parent points at the task a subtask was cut from.
type Parent struct {
	OwnerKey identity.PublicKey `json:"owner_key"`
	TaskID   string             `json:"task_id"`
}

// TaskSpec is the part of a task a worker sees.
type TaskSpec struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Body          string    `json:"body"`
	Tags          []string  `json:"tags"`
	Inputs        []BlobRef `json:"inputs"`
	Scope         string    `json:"scope,omitempty"`
	Size          int       `json:"size,omitempty"` // the owner's estimate; not used for any decision yet
	AllowSubtasks bool      `json:"allow_subtasks,omitempty"`
	Parent        *Parent   `json:"parent,omitempty"`
	Depth         int       `json:"depth,omitempty"`
	Feedback      string    `json:"feedback,omitempty"` // why an earlier result was rejected
	Released      []string  `json:"released,omitempty"` // why earlier workers released the task
}

// Grant is the owner's signed statement that a worker holds a task.
type Grant struct {
	V          int                `json:"v"`
	Task       TaskSpec           `json:"task"`
	Attempt    int                `json:"attempt"`
	OwnerKey   identity.PublicKey `json:"owner_key"`
	WorkerKey  identity.PublicKey `json:"worker_key"`
	ClaimedAt  int64              `json:"claimed_at"`
	LeaseUntil int64              `json:"lease_until"`
}

// Effort is what the worker reports it spent. It is carried and stored, and
// nothing reads it yet.
type Effort struct {
	Seconds int64 `json:"seconds,omitempty"`
	Tokens  int64 `json:"tokens,omitempty"`
}

// Submission is the worker's signed result.
type Submission struct {
	V           int                `json:"v"`
	TaskID      string             `json:"task_id"`
	Attempt     int                `json:"attempt"`
	OwnerKey    identity.PublicKey `json:"owner_key"`
	WorkerKey   identity.PublicKey `json:"worker_key"`
	Summary     string             `json:"summary"`
	Outputs     []BlobRef          `json:"outputs"`
	ClaimedAt   int64              `json:"claimed_at"`
	SubmittedAt int64              `json:"submitted_at"`
	Effort      Effort             `json:"effort"`
	Parent      *Parent            `json:"parent,omitempty"`
}

// Receipt is the owner's signed acceptance of a submission. It wraps the
// worker's envelope, so one object carries both signatures.
type Receipt struct {
	V          int               `json:"v"`
	Submission identity.Envelope `json:"submission"`
	AcceptedAt int64             `json:"accepted_at"`
	Size       int               `json:"size,omitempty"`
}

// OpenReceipt verifies both signatures of a receipt and that they belong to
// the owner and the worker the submission names.
func OpenReceipt(env identity.Envelope) (Receipt, Submission, error) {
	var r Receipt
	var s Submission
	if err := env.Open(TypeReceipt, &r); err != nil {
		return r, s, err
	}
	if err := r.Submission.Open(TypeSubmission, &s); err != nil {
		return r, s, err
	}
	if s.OwnerKey != env.Key {
		return r, s, errors.New("proto: receipt not signed by the task's owner")
	}
	if s.WorkerKey != r.Submission.Key {
		return r, s, errors.New("proto: submission not signed by its worker")
	}
	return r, s, nil
}

// Wire requests and responses of the peer API.

// MemberList is the body of both directions of POST /v1/peers: what a
// member tells another about itself and about the members it knows. A name
// is only taken from the member it names; the others are hints to try.
type MemberList struct {
	Name    string       `json:"name"`
	Addrs   []string     `json:"addrs"` // multiaddrs, public and LAN
	Members []MemberHint `json:"members,omitempty"`
}

// MemberHint is another member and where it was last seen.
type MemberHint struct {
	NodeKey identity.PublicKey `json:"node_key"`
	Addrs   []string           `json:"addrs,omitempty"`
}

// ClaimRequest asks an owner for work. Skip names tasks the worker already
// submitted a result for and whose owner's answer it still waits on: the
// owner does not hand those to it again, so a new attempt cannot bury a
// result that has not reached the owner.
type ClaimRequest struct {
	Tags        []string `json:"tags"`
	WaitSeconds int      `json:"wait_seconds"`
	Skip        []string `json:"skip,omitempty"`
}

// ClaimResponse carries a grant, or none when nothing fits.
type ClaimResponse struct {
	Grant *identity.Envelope `json:"grant,omitempty"`
}

// TaskRef names a held task; Note, Question and Reason are used by
// heartbeat, block and release.
type TaskRef struct {
	TaskID   string `json:"task_id"`
	Attempt  int    `json:"attempt"`
	Note     string `json:"note,omitempty"`
	Question string `json:"question,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// LeaseResponse answers a heartbeat.
type LeaseResponse struct {
	LeaseUntil int64 `json:"lease_until"`
}

// SubmitRequest carries the worker's signed submission.
type SubmitRequest struct {
	Envelope identity.Envelope `json:"envelope"`
}

// Result statuses a worker is told about.
const (
	ResultSubmitted = "submitted" // waiting for the owner
	ResultAccepted  = "accepted"
	ResultRejected  = "rejected"
	ResultStale     = "stale" // the attempt is no longer current; the result was kept aside
)

// ResultResponse answers a submission and a receipt request.
type ResultResponse struct {
	Status   string             `json:"status"`
	Receipt  *identity.Envelope `json:"receipt,omitempty"`
	Feedback string             `json:"feedback,omitempty"`
}

// ResultPush is an owner telling a worker, unasked, what became of its
// submission of one attempt. Only accepted and rejected are pushed.
type ResultPush struct {
	TaskID  string `json:"task_id"`
	Attempt int    `json:"attempt"`
	ResultResponse
}

// ErrorResponse is the body of every non-2xx answer.
type ErrorResponse struct {
	Error string `json:"error"`
}
