package idempotency

import (
	"context"
	"sync"
	"time"
)

// MemoryStore is a concurrency-safe in-process Store and Marker. It is the
// default when Redis is not wired and is used by unit tests. A MemoryStore is
// only shared by the service instance that owns it; multi-process deployments
// use RedisStore.
type MemoryStore struct {
	mu      sync.Mutex
	records map[string]*Record
	markers map[string]struct{}
}

// NewMemoryStore creates an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		records: make(map[string]*Record),
		markers: make(map[string]struct{}),
	}
}

// Claim implements Store.
func (m *MemoryStore) Claim(_ context.Context, requestID, name string) (bool, *Record, error) {
	if m == nil {
		return false, nil, ErrStoreUnavailable
	}
	requestID = NormalizeRequestID(requestID)

	m.mu.Lock()
	defer m.mu.Unlock()

	if rec, ok := m.records[requestID]; ok {
		cp := *rec
		return false, &cp, nil
	}

	now := time.Now().UTC()
	rec := &Record{
		RequestID: requestID,
		Name:      name,
		Status:    StatusPending,
		CreatedAt: now,
		UpdatedAt: now,
	}
	m.records[requestID] = rec
	cp := *rec
	return true, &cp, nil
}

// Complete implements Store.
func (m *MemoryStore) Complete(_ context.Context, requestID, taskID string) error {
	if m == nil {
		return ErrStoreUnavailable
	}
	requestID = NormalizeRequestID(requestID)

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.records[requestID]
	if !ok {
		now := time.Now().UTC()
		m.records[requestID] = &Record{
			RequestID: requestID,
			TaskID:    taskID,
			Status:    StatusSucceeded,
			Queued:    true,
			CreatedAt: now,
			UpdatedAt: now,
		}
		return nil
	}
	rec.Status = StatusSucceeded
	rec.Queued = true
	rec.TaskID = taskID
	rec.UpdatedAt = time.Now().UTC()
	return nil
}

// Release implements Store.
func (m *MemoryStore) Release(_ context.Context, requestID string) error {
	if m == nil {
		return ErrStoreUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.records, NormalizeRequestID(requestID))
	return nil
}

// Get implements Store.
func (m *MemoryStore) Get(_ context.Context, requestID string) (*Record, error) {
	if m == nil {
		return nil, ErrStoreUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.records[NormalizeRequestID(requestID)]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

// MarkOnce implements Marker.
func (m *MemoryStore) MarkOnce(_ context.Context, requestID string) (bool, error) {
	if m == nil {
		return false, ErrStoreUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	key := NormalizeRequestID(requestID)
	if _, ok := m.markers[key]; ok {
		return false, nil
	}
	m.markers[key] = struct{}{}
	return true, nil
}

// ReleaseMarker implements Marker.
func (m *MemoryStore) ReleaseMarker(_ context.Context, requestID string) error {
	if m == nil {
		return ErrStoreUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.markers, NormalizeRequestID(requestID))
	return nil
}

// SnapshotRecords returns a copy of all submission records. Intended for tests.
func (m *MemoryStore) SnapshotRecords() map[string]Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Record, len(m.records))
	for k, v := range m.records {
		out[k] = *v
	}
	return out
}

// MarkerCount returns the number of distinct marked request ids. Intended for tests.
func (m *MemoryStore) MarkerCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.markers)
}
