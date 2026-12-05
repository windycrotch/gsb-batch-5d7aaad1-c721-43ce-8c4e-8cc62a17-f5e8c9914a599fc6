// Package idempotency provides the stable request-id deduplication state for
// the example task submission flow and the worker-side once-only execution
// gate.
//
// The submission Store records the outcome of a caller request_id so that
// retries (serial or concurrent) observe the same result and never produce a
// second queued task. The Marker is used by workers to skip duplicate
// deliveries of the same request_id.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// RequestKeyPrefix namespaces submission records in Redis.
	RequestKeyPrefix = "ginblade:example-task:request:"
	// ProcessedKeyPrefix namespaces worker execution markers in Redis.
	ProcessedKeyPrefix = "ginblade:example-task:processed:"

	// StatusPending marks a claim whose delivery is still in progress.
	StatusPending = "pending"
	// StatusSucceeded marks a claim whose task has been durably enqueued.
	StatusSucceeded = "succeeded"

	// DefaultPendingTTL bounds how long a crashed in-flight claim blocks a
	// retry. The claim is deleted immediately on a failed delivery.
	DefaultPendingTTL = 5 * time.Minute
	// DefaultSuccessTTL keeps the successful submission record replayable.
	DefaultSuccessTTL = 7 * 24 * time.Hour
	// DefaultMarkerTTL keeps worker execution markers for duplicate redelivery.
	DefaultMarkerTTL = 7 * 24 * time.Hour

	// MaxRequestIDLength bounds the caller-supplied identifier (bytes and, for
	// the accepted ASCII alphabet, runes).
	MaxRequestIDLength = 128
)

// ErrInvalidRequestID is returned when a caller request_id is missing or malformed.
var ErrInvalidRequestID = errors.New("idempotency: invalid request_id")

// ErrRecordNotFound is returned by Complete when no claim exists.
var ErrRecordNotFound = errors.New("idempotency: submission record not found")

// requestIDPattern accepts common caller-generated identifiers: UUIDs, ULIDs,
// snowflake ids and human-readable ids using letters, digits and . _ : -.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ValidateRequestID reports whether id is a usable caller-generated request id.
// Surrounding whitespace is trimmed; empty, overly long or character-set
// violating values are rejected.
func ValidateRequestID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: empty request_id", ErrInvalidRequestID)
	}
	if len(id) > MaxRequestIDLength {
		return fmt.Errorf("%w: length %d exceeds max %d", ErrInvalidRequestID, len(id), MaxRequestIDLength)
	}
	if !requestIDPattern.MatchString(id) {
		return fmt.Errorf("%w: only letters, digits and . _ : - are allowed", ErrInvalidRequestID)
	}
	return nil
}

// NormalizeRequestID trims a request id for use as a state key component.
func NormalizeRequestID(id string) string {
	return strings.TrimSpace(id)
}

// RequestKey returns the Redis key holding the submission record for id.
func RequestKey(requestID string) string {
	return RequestKeyPrefix + NormalizeRequestID(requestID)
}

// ProcessedKey returns the Redis key holding the worker execution marker for id.
func ProcessedKey(requestID string) string {
	return ProcessedKeyPrefix + NormalizeRequestID(requestID)
}

// TaskIDFor returns the deterministic asynq task ID for a request id. Using a
// stable ID lets asynq reject a duplicate enqueue while the task record still
// exists in Redis, closing the crash-recovery window between the idempotency
// record and the queue.
func TaskIDFor(requestID string) string {
	sum := sha256.Sum256([]byte("ginblade:example-task:" + NormalizeRequestID(requestID)))
	return "exreq-" + hex.EncodeToString(sum[:16])
}

// Record is the persisted submission state for one caller request_id.
type Record struct {
	RequestID string    `json:"request_id"`
	Name      string    `json:"name"`
	TaskID    string    `json:"task_id,omitempty"`
	Status    string    `json:"status"`
	Queued    bool      `json:"queued"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Store is the atomic submission-state boundary used by the example service.
type Store interface {
	// Claim atomically creates a pending record for requestID when none
	// exists. claimed is true only for the caller that created the record;
	// otherwise the current record is returned.
	Claim(ctx context.Context, requestID, name string) (claimed bool, record *Record, err error)
	// Complete transitions a claimed record to succeeded with the delivered
	// asynq task id.
	Complete(ctx context.Context, requestID, taskID string) error
	// Release removes a claim after a failed delivery so the same request id
	// can be submitted again.
	Release(ctx context.Context, requestID string) error
	// Get returns the current record, or nil when no record exists.
	Get(ctx context.Context, requestID string) (*Record, error)
}

// Marker is the worker-side once-only execution gate.
type Marker interface {
	// MarkOnce returns true when this call owns the execution (first sight of
	// the request id), and false when the request id was already marked.
	MarkOnce(ctx context.Context, requestID string) (bool, error)
	// ReleaseMarker removes the marker so a failed business effect can be
	// retried by the queue.
	ReleaseMarker(ctx context.Context, requestID string) error
}

// NopMarker always grants execution. It is used when no dedup store is wired
// (for example legacy direct handler tests).
type NopMarker struct{}

// MarkOnce implements Marker.
func (NopMarker) MarkOnce(context.Context, string) (bool, error) { return true, nil }

// ReleaseMarker implements Marker.
func (NopMarker) ReleaseMarker(context.Context, string) error { return nil }
