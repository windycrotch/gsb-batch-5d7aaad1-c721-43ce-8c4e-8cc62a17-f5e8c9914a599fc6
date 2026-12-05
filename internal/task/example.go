package task

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hibiken/asynq"
)

const (
	// TypeExampleTask identifies the example async task.
	TypeExampleTask = "example:run"
)

// ExamplePayload is the payload for the example task.
type ExamplePayload struct {
	Name      string `json:"name"`
	RequestID string `json:"request_id,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
}

// NewExampleTask creates a new example task for async processing. The optional
// traceID is attached to the payload for log correlation.
func NewExampleTask(name string, traceID ...string) (*asynq.Task, error) {
	p := ExamplePayload{Name: name}
	if len(traceID) > 0 {
		p.TraceID = strings.TrimSpace(traceID[0])
	}
	return newExampleTask(p)
}

// NewExampleTaskWithRequestID creates an example task carrying the caller
// request_id used for queue-level and worker-level deduplication.
func NewExampleTaskWithRequestID(name, requestID, traceID string) (*asynq.Task, error) {
	return newExampleTask(ExamplePayload{
		Name:      name,
		RequestID: strings.TrimSpace(requestID),
		TraceID:   strings.TrimSpace(traceID),
	})
}

func newExampleTask(p ExamplePayload) (*asynq.Task, error) {
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("marshal example payload: %w", err)
	}
	return asynq.NewTask(TypeExampleTask, payload, asynq.MaxRetry(5)), nil
}
