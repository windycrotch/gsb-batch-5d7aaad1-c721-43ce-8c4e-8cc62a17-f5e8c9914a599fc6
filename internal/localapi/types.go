package localapi

import (
	"imece/internal/identity"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
)

// Counts summarises the node's work by status.
type Counts struct {
	Tasks map[string]int `json:"tasks"` // tasks this node gives out, by status
	Jobs  map[string]int `json:"jobs"`  // tasks this node took, by status
	Peers int            `json:"peers"`
}

// Status describes the node.
type Status struct {
	Key         identity.PublicKey `json:"key"`
	Fingerprint string             `json:"fingerprint"`
	Name        string             `json:"name"`
	Network     string             `json:"network"`   // the network id: derived from the secret, safe to show
	Connected   int                `json:"connected"` // members connected directly now
	Counts      Counts             `json:"counts"`
	// EventsCleared is the ID of the last event the user cleared; the
	// dashboard shows only the events after it.
	EventsCleared int64 `json:"events_cleared"`
}

// ClearResponse names the last event that is now cleared.
type ClearResponse struct {
	Through int64 `json:"through"`
}

// ReasonRequest carries the owner's reason for rejecting a result.
type ReasonRequest struct {
	Reason string `json:"reason"`
}

// ReopenRequest optionally replaces the task's text.
type ReopenRequest struct {
	Body *string `json:"body,omitempty"`
}

// ReceiptResponse carries the receipt an acceptance signed.
type ReceiptResponse struct {
	Receipt identity.Envelope `json:"receipt"`
}

// NextRequest asks for work; WaitSeconds is capped at MaxWaitSeconds.
type NextRequest struct {
	Tags        []string `json:"tags,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"`
}

// NextResponse holds the job, or null when no work turned up in time.
type NextResponse struct {
	Job *node.Job `json:"job"`
}

// NoteRequest is a progress note for a heartbeat.
type NoteRequest struct {
	Note string `json:"note,omitempty"`
}

// QuestionRequest is what a worker asks when it hands a task back blocked.
type QuestionRequest struct {
	Question string `json:"question"`
}

// ReleaseRequest is why a worker hands a task back unfinished.
type ReleaseRequest struct {
	Reason string `json:"reason"`
}

// PeerView is a peer as the API shows it: the node's record and the
// fingerprint of its key.
type PeerView struct {
	node.Peer
	Fingerprint string `json:"fingerprint"`
}

// JobResponse wraps a job.
type JobResponse struct {
	Job *node.Job `json:"job"`
}

// Re-exported so callers of the client need one import for the common types.
type (
	// NewTask is the body of a post.
	NewTask = queue.NewTask
	// Effort is the worker's reported cost.
	Effort = proto.Effort
)
