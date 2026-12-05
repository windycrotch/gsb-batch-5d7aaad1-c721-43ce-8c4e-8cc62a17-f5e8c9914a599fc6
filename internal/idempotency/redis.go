package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrStoreUnavailable is returned when the backing state store has no client
// or a Redis operation fails in a way that prevents dedup state access.
var ErrStoreUnavailable = errors.New("idempotency: store unavailable")

// RedisStore persists submission records and worker markers in Redis. It is
// safe for concurrent use and shares the Redis instance used by the
// application cache (the asynq queue lives on its own logical DB).
type RedisStore struct {
	rdb        *redis.Client
	pendingTTL time.Duration
	successTTL time.Duration
	markerTTL  time.Duration
}

// RedisOption configures a RedisStore.
type RedisOption func(*RedisStore)

// WithPendingTTL overrides the pending claim TTL.
func WithPendingTTL(d time.Duration) RedisOption {
	return func(s *RedisStore) {
		if d > 0 {
			s.pendingTTL = d
		}
	}
}

// WithSuccessTTL overrides the successful-record TTL.
func WithSuccessTTL(d time.Duration) RedisOption {
	return func(s *RedisStore) {
		if d > 0 {
			s.successTTL = d
		}
	}
}

// WithMarkerTTL overrides the worker marker TTL.
func WithMarkerTTL(d time.Duration) RedisOption {
	return func(s *RedisStore) {
		if d > 0 {
			s.markerTTL = d
		}
	}
}

// NewRedisStore wraps an existing go-redis client. A nil client yields a store
// whose operations return ErrStoreUnavailable.
func NewRedisStore(rdb *redis.Client, opts ...RedisOption) *RedisStore {
	s := &RedisStore{
		rdb:        rdb,
		pendingTTL: DefaultPendingTTL,
		successTTL: DefaultSuccessTTL,
		markerTTL:  DefaultMarkerTTL,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Available reports whether the store has an underlying Redis client.
func (s *RedisStore) Available() bool {
	return s != nil && s.rdb != nil
}

// Claim implements Store using an atomic SET NX so concurrent submissions for
// the same request_id have exactly one owner.
func (s *RedisStore) Claim(ctx context.Context, requestID, name string) (bool, *Record, error) {
	if !s.Available() {
		return false, nil, ErrStoreUnavailable
	}
	requestID = NormalizeRequestID(requestID)
	key := RequestKey(requestID)

	now := time.Now().UTC()
	rec := &Record{
		RequestID: requestID,
		Name:      name,
		Status:    StatusPending,
		CreatedAt: now,
		UpdatedAt: now,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return false, nil, fmt.Errorf("marshal claim record: %w", err)
	}

	// SetNX is the atomic claim. Retry once if the key vanished between the
	// failed NX and the follow-up GET (TTL/eviction race).
	for attempt := 0; attempt < 2; attempt++ {
		ok, err := s.rdb.SetNX(ctx, key, raw, s.pendingTTL).Result()
		if err != nil {
			return false, nil, fmt.Errorf("claim request %q: %w", requestID, err)
		}
		if ok {
			return true, rec, nil
		}

		existing, err := s.Get(ctx, requestID)
		if err != nil {
			return false, nil, err
		}
		if existing != nil {
			return false, existing, nil
		}
		// The record disappeared (expired/evicted); loop and claim again.
	}
	return false, nil, fmt.Errorf("claim request %q: key state changed concurrently", requestID)
}

// Complete implements Store by overwriting the claim with the succeeded record.
func (s *RedisStore) Complete(ctx context.Context, requestID, taskID string) error {
	if !s.Available() {
		return ErrStoreUnavailable
	}
	requestID = NormalizeRequestID(requestID)
	key := RequestKey(requestID)

	rec, err := s.Get(ctx, requestID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if rec == nil {
		rec = &Record{RequestID: requestID, CreatedAt: now}
	}
	rec.Status = StatusSucceeded
	rec.Queued = true
	rec.TaskID = taskID
	rec.UpdatedAt = now

	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal complete record: %w", err)
	}
	if err := s.rdb.Set(ctx, key, raw, s.successTTL).Err(); err != nil {
		return fmt.Errorf("complete request %q: %w", requestID, err)
	}
	return nil
}

// Release implements Store by deleting the claim key.
func (s *RedisStore) Release(ctx context.Context, requestID string) error {
	if !s.Available() {
		return ErrStoreUnavailable
	}
	if err := s.rdb.Del(ctx, RequestKey(requestID)).Err(); err != nil {
		return fmt.Errorf("release request %q: %w", NormalizeRequestID(requestID), err)
	}
	return nil
}

// Get implements Store.
func (s *RedisStore) Get(ctx context.Context, requestID string) (*Record, error) {
	if !s.Available() {
		return nil, ErrStoreUnavailable
	}
	raw, err := s.rdb.Get(ctx, RequestKey(requestID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get request %q: %w", NormalizeRequestID(requestID), err)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("unmarshal request record: %w", err)
	}
	return &rec, nil
}

// MarkOnce implements Marker with SET NX.
func (s *RedisStore) MarkOnce(ctx context.Context, requestID string) (bool, error) {
	if !s.Available() {
		return false, ErrStoreUnavailable
	}
	ok, err := s.rdb.SetNX(ctx, ProcessedKey(requestID), "1", s.markerTTL).Result()
	if err != nil {
		return false, fmt.Errorf("mark processed request %q: %w", NormalizeRequestID(requestID), err)
	}
	return ok, nil
}

// ReleaseMarker implements Marker.
func (s *RedisStore) ReleaseMarker(ctx context.Context, requestID string) error {
	if !s.Available() {
		return ErrStoreUnavailable
	}
	if err := s.rdb.Del(ctx, ProcessedKey(requestID)).Err(); err != nil {
		return fmt.Errorf("release processed marker %q: %w", NormalizeRequestID(requestID), err)
	}
	return nil
}
