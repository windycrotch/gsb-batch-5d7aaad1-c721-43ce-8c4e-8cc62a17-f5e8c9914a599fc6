// Package testing provides in-memory test doubles for the resources package.
package testing

import (
	"context"
	"sync"

	"github.com/HugeSpaceship/HugeSpaceship/internal/db/sqlc"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// MemoryStore is an in-memory ResourceStore used by tests. It keeps one record
// per hash and mirrors the primary-key behavior of the resources table.
type MemoryStore struct {
	mu      sync.Mutex
	records map[string]sqlc.Resource

	// FailInsert, when non-nil, is invoked on every InsertResource call.
	// Returning an error fails the insert without storing a record.
	FailInsert func(hash string) error
}

// NewMemoryStore creates an empty in-memory resource store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{records: make(map[string]sqlc.Resource)}
}

func (s *MemoryStore) CheckResource(_ context.Context, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.records[hash]
	return ok, nil
}

func (s *MemoryStore) GetResource(_ context.Context, hash string) (sqlc.Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.records[hash]
	if !ok {
		return sqlc.Resource{}, pgx.ErrNoRows
	}
	return res, nil
}

func (s *MemoryStore) InsertResource(_ context.Context, arg sqlc.InsertResourceParams) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.FailInsert != nil {
		if err := s.FailInsert(arg.Hash); err != nil {
			return err
		}
	}
	if _, exists := s.records[arg.Hash]; exists {
		return resources.ErrDuplicateResource
	}
	s.records[arg.Hash] = sqlc.Resource{
		Hash:         arg.Hash,
		ResourceType: arg.Type,
		Size:         pgtype.Int8{Int64: arg.Size, Valid: true},
		Uploader:     arg.Uploader,
	}
	return nil
}

func (s *MemoryStore) DeleteResource(_ context.Context, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, hash)
	return nil
}

// Count returns how many resource records currently exist.
func (s *MemoryStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

// HasRecord reports whether a record for hash exists.
func (s *MemoryStore) HasRecord(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.records[hash]
	return ok
}

// Records returns a snapshot copy of all stored resource records.
func (s *MemoryStore) Records() map[string]sqlc.Resource {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]sqlc.Resource, len(s.records))
	for k, v := range s.records {
		out[k] = v
	}
	return out
}

var _ resources.ResourceStore = &MemoryStore{}
