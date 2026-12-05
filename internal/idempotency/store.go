// Package idempotency implements request-idempotency for magellan's power
// write endpoint.
//
// Callers supply a self-generated idempotency key with a power request. The
// first submission of a key executes the BMC action and its terminal HTTP
// response is persisted. While that first request is in flight, concurrent
// submissions of the same key wait for and reuse its single result instead of
// issuing a second BMC action. After completion, repeat submissions within the
// key's time-to-live return the stored response verbatim, so a retried request
// can never cause a second Redfish Reset. A key reused with a different target
// or action is rejected as a conflict.
//
// The store is backed by a SQLite database so completed records survive a
// daemon restart. An in-memory registry (map + completion channels) coordinates
// requests inside one process; the database is the durable source of truth
// across processes. A record left in the "executing" state by a process that
// died before recording an outcome is recovered on the next open as an honest
// "issued but unconfirmed" terminal result — it is never silently retried and
// never reported as a definite success or failure.
package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"
)

// DefaultTTL is how long a completed idempotency record remains valid after its
// first request. Replays past the TTL are treated as new requests. 24h mirrors
// typical maintenance-window lengths and keeps the replay window well beyond
// realistic retry/redelivery delays.
const DefaultTTL = 24 * time.Hour

// Status is the lifecycle state of an idempotency record.
type Status string

const (
	// StatusExecuting means the leader request is still running and no terminal
	// response has been recorded yet.
	StatusExecuting Status = "executing"
	// StatusCompleted means a terminal HTTP response (success or failure) has
	// been recorded and replays return it verbatim.
	StatusCompleted Status = "completed"
)

// Sentinel errors. Callers should use errors.Is to branch on these.
var (
	// ErrConflict is returned when a key is reused with a request whose
	// fingerprint (target/action) differs from the first submission.
	ErrConflict = errors.New("idempotency key conflict")
	// ErrDraining is returned when the daemon has begun shutting down and a
	// brand-new key is submitted. Replays of keys already known to the store are
	// still admitted so in-flight work can converge.
	ErrDraining = errors.New("daemon is draining and rejects new power requests")
	// ErrNotFound is returned when no record exists for a key (e.g. waiting on
	// an unknown key).
	ErrNotFound = errors.New("idempotency record not found")
)

// Record is one persisted idempotency entry.
type Record struct {
	// Key is the caller-supplied idempotency key.
	Key string
	// Fingerprint is the canonical encoding of the request's semantics (target
	// BMC/system and action). Same key + different fingerprint is a conflict.
	Fingerprint string
	// Status is executing or completed.
	Status Status
	// StatusCode is the terminal HTTP status recorded for the leader request.
	StatusCode int
	// Response is the exact JSON body returned for the leader request; replays
	// write it byte-for-byte.
	Response []byte
	// CreatedAt is when the leader request acquired the key.
	CreatedAt time.Time
	// ExpiresAt is when the record leaves its validity window.
	ExpiresAt time.Time
	// CompletedAt is when the terminal response was recorded (nil while
	// executing).
	CompletedAt *time.Time
}

// Config configures a Store. The zero value is not valid; use Open which
// applies defaults.
type Config struct {
	// Path is the SQLite database file. Empty selects an in-memory database:
	// idempotency still works within the process but does not survive restart.
	Path string
	// TTL bounds record validity. Defaults to DefaultTTL when <= 0.
	TTL time.Duration
	// SweepInterval is how often the background sweeper removes expired
	// records. Defaults to TTL/2 (minimum one minute) when <= 0. Expired rows
	// are also rejected lazily on Acquire, so the sweeper is only a cleanup.
	SweepInterval time.Duration
	// Now is the clock used for timestamps and expiry. Defaults to time.Now;
	// tests inject a controllable clock.
	Now func() time.Time
}

// Store coordinates in-process requests and persists idempotency records.
type Store struct {
	db  *sql.DB
	now func() time.Time
	ttl time.Duration

	mu      sync.Mutex
	entries map[string]*entry

	draining atomic.Bool

	stopSweep chan struct{}
	sweeperWG sync.WaitGroup
	closeOnce sync.Once
}

// entry is the in-memory coordination object for one key. All field access is
// serialized by Store.mu; waiters block on done without holding the lock.
type entry struct {
	record *Record
	done   chan struct{}
	closed bool
}

func (e *entry) snapshot() *Record {
	r := *e.record
	if e.record.Response != nil {
		r.Response = append([]byte(nil), e.record.Response...)
	}
	if e.record.CompletedAt != nil {
		t := *e.record.CompletedAt
		r.CompletedAt = &t
	}
	return &r
}

// Open creates (or reopens) the idempotency database at cfg.Path and recovers
// any records left "executing" by a previous process. When cfg.Path is empty an
// in-memory database is used.
func Open(cfg Config) (*Store, error) {
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = cfg.TTL / 2
		if cfg.SweepInterval < time.Minute {
			cfg.SweepInterval = time.Minute
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	dsn := cfg.Path
	if dsn == "" {
		// A single connection (see SetMaxOpenConns below) keeps the in-memory
		// database alive for the store's lifetime.
		dsn = ":memory:"
	} else if dir := filepath.Dir(cfg.Path); dir != "" && dir != "." {
		// Ensure the on-disk location exists so a default state directory or a
		// custom path under a not-yet-created tree opens cleanly.
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create idempotency database directory %q: %w", dir, err)
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open idempotency database %q: %w", cfg.Path, err)
	}
	// Serialize all access through one connection: Acquire's read-then-insert
	// becomes race-free without explicit transactions, and the in-memory DSN is
	// safe. BMC work happens outside the store lock, so contention is limited
	// to short metadata operations.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("configure idempotency database: %w", err)
	}
	if cfg.Path != "" {
		if _, err := db.Exec(`PRAGMA journal_mode = WAL;`); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable WAL on idempotency database: %w", err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create idempotency schema: %w", err)
	}

	s := &Store{
		db:        db,
		now:       cfg.Now,
		ttl:       cfg.TTL,
		entries:   make(map[string]*entry),
		stopSweep: make(chan struct{}),
	}
	if err := s.recoverExecuting(); err != nil {
		_ = db.Close()
		return nil, err
	}

	s.sweeperWG.Add(1)
	go s.sweepLoop(cfg.SweepInterval)
	return s, nil
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS power_idempotency (
    key           TEXT PRIMARY KEY,
    fingerprint   TEXT NOT NULL,
    status        TEXT NOT NULL,
    status_code   INTEGER NOT NULL,
    response      BLOB,
    created_at    TEXT NOT NULL,
    expires_at    TEXT NOT NULL,
    completed_at  TEXT
);`

// recoveredResponse is the terminal body recorded for a request whose leader
// process vanished before it could record an outcome. It states plainly that
// the BMC action may already have been issued without a confirmed result,
// instead of pretending success or failure.
var recoveredResponse = []byte(`{"issued":true,"status":"unknown","error":"the previous daemon process exited while this request was in flight; the BMC action may have been issued but its result was never confirmed"}`)

// recoverExecuting flips every leftover executing row into a completed
// 202 ("accepted, outcome unconfirmed") record. It runs once at Open, i.e.
// after a restart, so the persisted key immediately blocks re-execution and
// replays the honest unconfirmed result.
func (s *Store) recoverExecuting() error {
	now := s.now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.Exec(`
		UPDATE power_idempotency
		SET status = ?, status_code = ?, response = ?, completed_at = ?
		WHERE status = ?`,
		string(StatusCompleted), http.StatusAccepted, recoveredResponse, now, string(StatusExecuting))
	if err != nil {
		return fmt.Errorf("recover in-flight idempotency records: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Warn().Int64("records", n).Msg("recovered idempotency records left executing by a previous daemon process; marked issued-but-unconfirmed")
	}
	return nil
}

// Acquire looks up key and behaves as follows:
//
//   - Unknown key: a new executing record is persisted and the returned lease
//     is non-nil. The caller owns the single BMC action for this key and must
//     call lease.Complete or lease.Fail exactly once.
//   - Known key, identical fingerprint, still executing: lease is nil and the
//     returned record describes the in-flight request; the caller should Wait
//     on the key and replay the result.
//   - Known key, identical fingerprint, completed: lease is nil and the record
//     carries the stored terminal response for immediate replay.
//   - Known key, different fingerprint: ErrConflict.
//   - Draining store, unknown key: ErrDraining. Known keys still merge/replay.
func (s *Store) Acquire(_ context.Context, key, fingerprint string) (*Lease, *Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Fast path: the key is already coordinated in this process. An expired
	// in-memory entry falls through to the database path, which deletes the
	// stale row and treats the submission as new.
	if e, ok := s.entries[key]; ok && e.record.ExpiresAt.After(s.now()) {
		rec := e.snapshot()
		if rec.Fingerprint != fingerprint {
			return nil, nil, conflictError(key)
		}
		return nil, rec, nil
	} else if ok {
		delete(s.entries, key)
	}

	row, err := s.loadRowLocked(key)
	if err != nil {
		return nil, nil, err
	}
	if row != nil && !row.ExpiresAt.After(s.now()) {
		// Expired: drop it and treat the submission as new.
		if err := s.deleteRowLocked(key); err != nil {
			return nil, nil, err
		}
		row = nil
	}
	if row != nil {
		if row.Fingerprint != fingerprint {
			return nil, nil, conflictError(key)
		}
		if row.Status == StatusExecuting {
			// Defensive: Open normally recovers these, but a row can land here
			// if the sweeper/Open ordering ever changes.
			row = s.markRecoveredLocked(row)
		}
		s.entries[key] = &entry{record: row, done: closedChan(), closed: true}
		return nil, row, nil
	}

	if s.draining.Load() {
		return nil, nil, fmt.Errorf("%w: key %q", ErrDraining, key)
	}

	now := s.now()
	rec := &Record{
		Key:         key,
		Fingerprint: fingerprint,
		Status:      StatusExecuting,
		StatusCode:  0,
		CreatedAt:   now,
		ExpiresAt:   now.Add(s.ttl),
	}
	if err := s.insertRowLocked(rec); err != nil {
		return nil, nil, err
	}
	s.entries[key] = &entry{record: rec, done: make(chan struct{})}
	return &Lease{store: s, key: key}, nil, nil
}

// Wait blocks until the record for key reaches a terminal state, the context
// is cancelled, or the store closes. It returns the freshest record snapshot.
func (s *Store) Wait(ctx context.Context, key string) (*Record, error) {
	s.mu.Lock()
	e, ok := s.entries[key]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: key %q", ErrNotFound, key)
	}
	done := e.done
	s.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if e2, ok := s.entries[key]; ok {
		return e2.snapshot(), nil
	}
	return nil, fmt.Errorf("%w: key %q", ErrNotFound, key)
}

// Lease is held by the single leader request that acquired a key.
type Lease struct {
	store *Store
	key   string
	done  bool
}

// Key returns the idempotency key the lease was granted for.
func (l *Lease) Key() string { return l.key }

// Complete records the terminal HTTP response and unblocks all waiters.
func (l *Lease) Complete(statusCode int, response []byte) error {
	return l.store.finish(l, statusCode, response)
}

// Fail records a terminal error response and unblocks all waiters. A failed
// first attempt is itself a terminal idempotent result: replays get the same
// error rather than triggering a retry.
func (l *Lease) Fail(statusCode int, response []byte) error {
	return l.store.finish(l, statusCode, response)
}

func (s *Store) finish(l *Lease, statusCode int, response []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.done {
		return fmt.Errorf("idempotency lease for key %q already finalized", l.key)
	}
	e, ok := s.entries[l.key]
	if !ok {
		return fmt.Errorf("%w: key %q", ErrNotFound, l.key)
	}
	completedAt := s.now()
	rec := e.record
	rec.Status = StatusCompleted
	rec.StatusCode = statusCode
	rec.Response = append([]byte(nil), response...)
	rec.CompletedAt = &completedAt
	if err := s.updateRowLocked(rec); err != nil {
		return err
	}
	if !e.closed {
		close(e.done)
		e.closed = true
	}
	l.done = true
	return nil
}

// BeginDrain marks the store as shutting down. Unknown keys are then rejected
// with ErrDraining; existing keys continue to merge and replay so in-flight
// requests converge.
func (s *Store) BeginDrain() { s.draining.Store(true) }

// Draining reports whether BeginDrain has been called.
func (s *Store) Draining() bool { return s.draining.Load() }

// Close stops the sweeper and closes the database. It is safe to call once.
func (s *Store) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.stopSweep)
		s.sweeperWG.Wait()
		err = s.db.Close()
	})
	return err
}

// sweepLoop periodically deletes expired records from both the database and the
// in-memory registry. Correctness does not depend on it (Acquire lazily drops
// expired rows), it only bounds disk and memory growth.
func (s *Store) sweepLoop(interval time.Duration) {
	defer s.sweeperWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopSweep:
			return
		case <-ticker.C:
			if err := s.purgeExpired(); err != nil {
				log.Error().Err(err).Msg("idempotency sweeper failed")
			}
		}
	}
}

func (s *Store) purgeExpired() error {
	now := s.now().UTC().Format(time.RFC3339Nano)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`DELETE FROM power_idempotency WHERE expires_at <= ?`, now); err != nil {
		return err
	}
	for k, e := range s.entries {
		if !e.record.ExpiresAt.After(s.now()) {
			delete(s.entries, k)
		}
	}
	return nil
}

func conflictError(key string) error {
	return fmt.Errorf("%w: key %q was already used with a different target or action; reuse the original request or generate a new key", ErrConflict, key)
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// markRecoveredLocked converts an executing row loaded from disk into its
// honest terminal form and persists the conversion. Caller holds s.mu.
func (s *Store) markRecoveredLocked(rec *Record) *Record {
	now := s.now()
	rec.Status = StatusCompleted
	rec.StatusCode = http.StatusAccepted
	rec.Response = append([]byte(nil), recoveredResponse...)
	rec.CompletedAt = &now
	if err := s.updateRowLocked(rec); err != nil {
		log.Error().Err(err).Str("key", rec.Key).Msg("failed to persist recovered idempotency record")
	}
	return rec
}

// --- database helpers; all callers hold s.mu and the pool serializes access ---

func (s *Store) loadRowLocked(key string) (*Record, error) {
	row := s.db.QueryRow(`
		SELECT key, fingerprint, status, status_code, response, created_at, expires_at, completed_at
		FROM power_idempotency WHERE key = ?`, key)
	rec := &Record{}
	var createdAt, expiresAt string
	var completedAt sql.NullString
	var response []byte
	if err := row.Scan(&rec.Key, &rec.Fingerprint, &rec.Status, &rec.StatusCode,
		&response, &createdAt, &expiresAt, &completedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load idempotency record %q: %w", key, err)
	}
	rec.Response = response
	rec.CreatedAt = parseTime(createdAt)
	rec.ExpiresAt = parseTime(expiresAt)
	if completedAt.Valid {
		t := parseTime(completedAt.String)
		rec.CompletedAt = &t
	}
	return rec, nil
}

func (s *Store) insertRowLocked(rec *Record) error {
	_, err := s.db.Exec(`
		INSERT INTO power_idempotency (key, fingerprint, status, status_code, response, created_at, expires_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL)`,
		rec.Key, rec.Fingerprint, string(rec.Status), rec.StatusCode, rec.Response,
		rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		rec.ExpiresAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("persist idempotency record %q: %w", rec.Key, err)
	}
	return nil
}

func (s *Store) updateRowLocked(rec *Record) error {
	var completedAt any
	if rec.CompletedAt != nil {
		completedAt = rec.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.Exec(`
		UPDATE power_idempotency
		SET fingerprint = ?, status = ?, status_code = ?, response = ?, created_at = ?, expires_at = ?, completed_at = ?
		WHERE key = ?`,
		rec.Fingerprint, string(rec.Status), rec.StatusCode, rec.Response,
		rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		rec.ExpiresAt.UTC().Format(time.RFC3339Nano), completedAt, rec.Key)
	if err != nil {
		return fmt.Errorf("update idempotency record %q: %w", rec.Key, err)
	}
	return nil
}

func (s *Store) deleteRowLocked(key string) error {
	if _, err := s.db.Exec(`DELETE FROM power_idempotency WHERE key = ?`, key); err != nil {
		return fmt.Errorf("delete idempotency record %q: %w", key, err)
	}
	return nil
}

func parseTime(v string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t
}
