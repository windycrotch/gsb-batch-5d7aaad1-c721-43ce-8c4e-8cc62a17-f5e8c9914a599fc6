// Package store implements a sharded concurrent in-memory key-value store with
// support for multiple data types, TTL-based expiration, and persistence.
//
// Concurrency model:
//   - The store is partitioned into 16 shards; each shard protects its map with
//     an independent sync.RWMutex. This design reduces lock contention under
//     high concurrency compared to a single global lock.
//   - Keys are assigned to shards using the FNV-1a 32-bit hash of the key
//     modulo NumShards.
//   - Expired keys are removed via a combination of lazy deletion on access
//     (Get, Incr) and a background active expiry goroutine that samples keys
//     in each shard.
//
// Persistence:
//   - RDB snapshots write the entire dataset to a custom binary file.
//   - AOF journaling logs every mutating command in RESP format.
package store

import (
	"bufio"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// Exported error values returned by Store operations.
var (
	ErrKeyNotFound = fmt.Errorf("key not found")
	ErrKeyExpired  = fmt.Errorf("key expired")
	ErrWrongType   = fmt.Errorf("wrong type")
	ErrWrongNode   = fmt.Errorf("wrong node")
)

// NumShards is the number of shards in the store.
const NumShards = 16

// Entry represents a value stored in the database with an optional expiration time.
type Entry struct {
	Value     interface{}
	ExpiresAt *time.Time
}

// Shard holds a portion of the data store protected by its own RWMutex.
type Shard struct {
	data map[string]*Entry
	mu   sync.RWMutex
}

// Store represents a sharded concurrent in-memory key-value store.
// It supports strings, hashes, lists, TTL-based expiration, atomic
// increment, and optional AOF/RDB persistence.
type Store struct {
	shards [NumShards]*Shard
	// aof is the active append-only writer. It is an atomic pointer so an AOF
	// rewrite can publish a freshly opened writer without racing concurrent
	// logAOF callers.
	aof       atomic.Pointer[AOFWriter]
	config    *StoreConfig
	done      chan struct{}
	stopOnce  sync.Once
	rdbMu     sync.Mutex
	aofMu     sync.Mutex
	rewriteWG sync.WaitGroup
	// replaying is set while LoadAOF replays history; replay must not log
	// the replayed commands back into the AOF.
	replaying atomic.Bool
}

// StoreConfig holds configuration for the store, including persistence paths
// and the interval between active expiry garbage-collection passes.
type StoreConfig struct {
	AOFPath    string
	RDBPath    string
	GCInterval time.Duration
}

// New creates and initializes a new Store with the given configuration.
// It allocates NumShards shards and starts a background active expiry
// goroutine when config is nil or GCInterval is non-negative.
func New(config *StoreConfig) *Store {
	s := &Store{
		config: config,
		done:   make(chan struct{}),
	}

	for i := 0; i < NumShards; i++ {
		s.shards[i] = &Shard{
			data: make(map[string]*Entry),
		}
	}

	if config == nil || config.GCInterval >= 0 {
		s.startGC()
	}

	return s
}

// getShard returns the shard for a given key using FNV-1a hashing.
// The hash is computed over the raw key bytes and reduced modulo NumShards
// to select the target shard. This keeps related keys colocated and
// distributes load evenly across shards.
func (s *Store) getShard(key string) *Shard {
	h := fnv.New32a()
	h.Write([]byte(key))
	hashValue := h.Sum32()
	return s.shards[hashValue%NumShards]
}

func (s *Store) logAOF(cmd []string) {
	if s.replaying.Load() {
		return
	}
	w := s.aof.Load()
	if w == nil {
		return
	}
	if err := w.LogOperation(cmd); err != nil {
		slog.Error("failed to log aof operation", "command", cmd, "error", err)
	}
}

// Set stores a key with the given value and optional expiry time.
// It is safe for concurrent use by multiple goroutines.
func (s *Store) Set(key string, value interface{}, expiry *time.Time) error {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	shard.data[key] = &Entry{
		Value:     value,
		ExpiresAt: expiry,
	}

	// Persist the absolute expiration instant (PXAT) so a restart restores
	// the exact deadline instead of resetting the TTL to its original value.
	s.logAOF(EncodeSetCommand(key, formatAOFValue(value), expiry))

	return nil
}

// Get retrieves the value associated with key.
// It performs lazy deletion: if the key has expired, Get returns
// ErrKeyExpired without removing the key from the shard.
// It is safe for concurrent use by multiple goroutines.
func (s *Store) Get(key string) (interface{}, error) {
	shard := s.getShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	// Check if key exists
	entry, ok := shard.data[key]
	if !ok {
		return nil, ErrKeyNotFound
	}

	// Check expiry — lazy deletion: return error but do not delete
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		return nil, ErrKeyExpired
	}

	return entry.Value, nil
}

// Incr atomically increments the numeric value stored at key by one.
// If the key does not exist, it is initialized to 1. The operation is
// performed under the shard's write lock so it is safe for concurrent use.
func (s *Store) Incr(key string) (int64, error) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	// Get existing value
	entry, ok := shard.data[key]
	if !ok {
		// Key doesn't exist, initialize to 0
		shard.data[key] = &Entry{
			Value:     int64(1),
			ExpiresAt: nil,
		}

		s.logAOF([]string{"INCR", key})

		return 1, nil
	}

	// Check expiry
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		delete(shard.data, key)
		shard.data[key] = &Entry{
			Value:     int64(1),
			ExpiresAt: nil,
		}

		s.logAOF([]string{"INCR", key})

		return 1, nil
	}

	// Check type and increment
	switch v := entry.Value.(type) {
	case int64:
		newVal := v + 1
		entry.Value = newVal

		s.logAOF([]string{"INCR", key})

		return newVal, nil
	case int:
		newVal := int64(v) + 1
		entry.Value = newVal

		s.logAOF([]string{"INCR", key})

		return newVal, nil
	case string:
		// Try to parse as integer
		var intVal int64
		if _, err := fmt.Sscanf(v, "%d", &intVal); err != nil {
			return 0, ErrWrongType
		}
		newVal := intVal + 1
		entry.Value = newVal

		s.logAOF([]string{"INCR", key})

		return newVal, nil
	default:
		return 0, ErrWrongType
	}
}

// Del deletes one or more keys and returns the number of keys removed.
// Each key is locked individually at the shard level; the operation is
// safe for concurrent use by multiple goroutines.
func (s *Store) Del(keys ...string) (int, error) {
	count := 0
	for _, key := range keys {
		shard := s.getShard(key)
		shard.mu.Lock()
		if _, ok := shard.data[key]; ok {
			delete(shard.data, key)
			count++

			s.logAOF([]string{"DEL", key})
		}
		shard.mu.Unlock()
	}
	return count, nil
}

// Expire sets a relative TTL on an existing key. It returns true if the
// timeout was set, or false if the key does not exist. The resulting absolute
// deadline is recorded in the AOF as PEXPIREAT so restart preserves the
// remaining lifetime.
func (s *Store) Expire(key string, duration time.Duration) bool {
	return s.ExpireAt(key, time.Now().Add(duration))
}

// ExpireAt sets the absolute expiration instant of an existing key. It
// returns true if the deadline was set, or false if the key does not exist.
func (s *Store) ExpireAt(key string, at time.Time) bool {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	return s.expireAtLocked(key, at)
}

// expireAtLocked applies an absolute deadline. The caller must hold the write
// lock of the key's shard (or all shard locks via LockAll, as in a MULTI/
// EXEC transaction).
func (s *Store) expireAtLocked(key string, at time.Time) bool {
	shard := s.getShard(key)
	entry, ok := shard.data[key]
	if !ok {
		return false
	}
	expiresAt := at
	entry.ExpiresAt = &expiresAt
	s.logAOF(EncodeExpireAtCommand(key, at))
	return true
}

// Persist removes the expiration from a key. It returns true if the key had
// an expiration that was removed, false if the key does not exist or already
// has no TTL. The change is recorded in the AOF as PERSIST.
func (s *Store) Persist(key string) bool {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	entry, ok := shard.data[key]
	if !ok || entry.ExpiresAt == nil {
		return false
	}
	entry.ExpiresAt = nil
	s.logAOF([]string{"PERSIST", key})
	return true
}

// ExpiresAt returns the absolute expiration instant of a key. It returns the
// deadline and true when the key exists with a TTL, a nil pointer and true
// when the key exists without expiry, and nil and false when the key does not
// exist (or has already expired).
func (s *Store) ExpiresAt(key string) (*time.Time, bool) {
	shard := s.getShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	entry, ok := shard.data[key]
	if !ok {
		return nil, false
	}
	if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
		return nil, false
	}
	return entry.ExpiresAt, true
}

// TTL returns the remaining time to live of a key.
// It returns -2s if the key does not exist, -1s if the key exists
// but has no expiry, and a positive duration otherwise.
func (s *Store) TTL(key string) time.Duration {
	shard := s.getShard(key)
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	entry, ok := shard.data[key]
	if !ok {
		return -2 * time.Second // Key does not exist
	}

	if entry.ExpiresAt == nil {
		return -1 * time.Second // Key exists but has no expiry
	}

	remaining := time.Until(*entry.ExpiresAt)
	if remaining < 0 {
		return -2 * time.Second
	}

	return remaining
}

// Keys returns all non-expired keys in the store.
// The pattern argument is currently reserved; all keys are returned.
// It is safe for concurrent use because it acquires a read lock on
// each shard while iterating.
func (s *Store) Keys(pattern string) []string {
	keys := make([]string, 0)

	for _, shard := range s.shards {
		shard.mu.RLock()
		for k, entry := range shard.data {
			// Check expiry
			if entry.ExpiresAt != nil && time.Now().After(*entry.ExpiresAt) {
				continue
			}
			keys = append(keys, k)
		}
		shard.mu.RUnlock()
	}

	return keys
}

// GC scans all shards and removes expired keys, returning the number
// of keys deleted. It acquires a write lock on each shard sequentially.
func (s *Store) GC() int {
	now := time.Now()
	removed := 0

	for _, shard := range s.shards {
		shard.mu.Lock()
		for key, entry := range shard.data {
			if entry.ExpiresAt != nil && now.After(*entry.ExpiresAt) {
				delete(shard.data, key)
				removed++
			}
		}
		shard.mu.Unlock()
	}

	return removed
}

// isExpired checks if an entry has expired
func isExpired(expiresAt *time.Time) bool {
	return expiresAt != nil && time.Now().After(*expiresAt)
}

func (s *Store) startGC() {
	interval := 100 * time.Millisecond
	if s.config != nil && s.config.GCInterval > 0 {
		interval = s.config.GCInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-ticker.C:
				s.activeExpiry()
			}
		}
	}()
}

func (s *Store) activeExpiry() {
	for i := 0; i < NumShards; i++ {
		shard := s.shards[i]
		for {
			shard.mu.Lock()
			// Collect up to 20 keys that have expiry set
			sampled := 0
			expired := 0
			now := time.Now()
			for key, entry := range shard.data {
				if entry.ExpiresAt != nil {
					sampled++
					if now.After(*entry.ExpiresAt) {
						delete(shard.data, key)
						expired++
					}
				}
				if sampled >= 20 {
					break
				}
			}
			shard.mu.Unlock()

			// If less than 25% expired, move to next shard
			if sampled == 0 || float64(expired)/float64(sampled) < 0.25 {
				break
			}
			// Otherwise repeat this shard immediately
		}
	}
}

// Stop signals background goroutines to exit and closes the AOF writer.
// It is safe to call multiple times. Prefer ClosePersistence during graceful
// shutdown because it also waits for an in-flight AOF rewrite to finish.
func (s *Store) Stop() {
	s.stopOnce.Do(func() {
		close(s.done)
	})
	if w := s.aof.Load(); w != nil {
		if err := w.Close(); err != nil {
			slog.Error("failed to close aof", "error", err)
		}
	}
}

// ClosePersistence performs the final persistence teardown used by graceful
// shutdown: it stops the background expiry goroutine, waits for any
// background AOF rewrite to reach completion (bounded by timeout), and then
// flushes, fsyncs and closes the active AOF. It must be called only after
// all network entries have stopped dispatching requests.
func (s *Store) ClosePersistence() error {
	s.stopOnce.Do(func() {
		close(s.done)
	})

	if !s.WaitRewrite(15 * time.Second) {
		slog.Warn("closing persistence while an AOF rewrite is still in progress")
	}

	if w := s.aof.Load(); w != nil {
		if err := w.Close(); err != nil {
			return fmt.Errorf("close aof: %w", err)
		}
	}
	return nil
}

// WaitRewrite blocks until all background AOF rewrite goroutines have
// finished, or until timeout elapses. It returns true when no rewrite was
// still running at the end of the wait.
func (s *Store) WaitRewrite(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.rewriteWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// SaveRDBBackground launches SaveRDB in a background goroutine.
// If a save is already in progress, the call is ignored.
func (s *Store) SaveRDBBackground() {
	go func() {
		if !s.rdbMu.TryLock() {
			return
		}
		defer s.rdbMu.Unlock()
		if s.config != nil && s.config.RDBPath != "" {
			if err := s.SaveRDB(s.config.RDBPath); err != nil {
				slog.Error("background rdb save failed", "error", err)
			}
		}
	}()
}

// RewriteAOF creates a new, compacted AOF file from the current dataset and
// atomically replaces the active AOF.
//
// Correctness protocol:
//   - The compacted snapshot is written to "<aof>.tmp" using absolute
//     expiration deadlines (PXAT/PEXPIREAT), so TTLs survive the rewrite and
//     the subsequent restart unchanged.
//   - Immediately before encoding the snapshot the store acquires write locks
//     on ALL shards (LockAll) and keeps them until the file has been renamed
//     and the new writer published. Every mutating path updates memory and
//     appends its AOF record while holding its shard lock (transactions hold
//     all shard locks), so the barrier gives a point-in-time consistent
//     snapshot and guarantees no append is in flight during the swap.
//   - Writes that arrive while the rewrite is in progress block on their
//     shard lock; once the barrier releases they execute against the NEW AOF
//     (the compacted snapshot + their record), so no command is lost and the
//     replayed key set equals the in-memory key set at swap time.
//
// If any step fails before the swap, the old AOF stays active and untouched;
// the temporary file is removed.
func (s *Store) RewriteAOF() error {
	w := s.aof.Load()
	if w == nil {
		return nil
	}

	tmpPath := w.Filename() + ".tmp"
	tmp, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("failed to create temp AOF file: %w", err)
	}
	bw := bufio.NewWriterSize(tmp, 64*1024)

	removeTmp := func() {
		_ = bw.Flush()
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	// Freeze the keyspace for the snapshot encode + file swap.
	s.LockAll()

	var writeErr error
	encode := func(cmd []string) {
		if writeErr != nil {
			return
		}
		if _, err := bw.Write(resp.FormatCommand(cmd)); err != nil {
			writeErr = fmt.Errorf("failed to write AOF entry: %w", err)
		}
	}

	for _, shard := range s.shards {
		for key, entry := range shard.data {
			if isExpired(entry.ExpiresAt) {
				continue
			}
			switch v := entry.Value.(type) {
			case string:
				encode(EncodeSetCommand(key, v, entry.ExpiresAt))
			case int64:
				encode(EncodeSetCommand(key, strconv.FormatInt(v, 10), entry.ExpiresAt))
			case int:
				encode(EncodeSetCommand(key, strconv.Itoa(v), entry.ExpiresAt))
			case float64, float32, bool:
				encode(EncodeSetCommand(key, formatAOFValue(v), entry.ExpiresAt))
			case *Hash:
				fields := v.GetFields()
				for field, val := range fields {
					encode([]string{"HSET", key, field, val})
					if writeErr != nil {
						break
					}
				}
				if entry.ExpiresAt != nil && writeErr == nil {
					encode(EncodeExpireAtCommand(key, *entry.ExpiresAt))
				}
			case *List:
				elements := v.GetElements()
				if len(elements) > 0 {
					cmd := make([]string, 0, len(elements)+2)
					cmd = append(cmd, "RPUSH", key)
					cmd = append(cmd, elements...)
					encode(cmd)
				}
				if entry.ExpiresAt != nil && writeErr == nil {
					encode(EncodeExpireAtCommand(key, *entry.ExpiresAt))
				}
			default:
				// Never silently drop an unknown value type from the rewrite.
				encode(EncodeSetCommand(key, formatAOFValue(entry.Value), entry.ExpiresAt))
			}
			if writeErr != nil {
				break
			}
		}
		if writeErr != nil {
			break
		}
	}

	if writeErr != nil {
		s.UnlockAll()
		removeTmp()
		return writeErr
	}

	if err := bw.Flush(); err != nil {
		s.UnlockAll()
		removeTmp()
		return fmt.Errorf("failed to flush temp AOF file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		s.UnlockAll()
		removeTmp()
		return fmt.Errorf("failed to sync temp AOF file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		s.UnlockAll()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to close temp AOF file: %w", err)
	}

	// Swap under the barrier: close the old writer (flush + fsync + stop its
	// background fsync goroutine), atomically replace the file, reopen and
	// publish the new writer. No mutator can append during this window.
	if err := w.Close(); err != nil {
		s.UnlockAll()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to close current AOF: %w", err)
	}

	if err := os.Rename(tmpPath, w.Filename()); err != nil {
		s.UnlockAll()
		return fmt.Errorf("failed to rename temp AOF file: %w", err)
	}

	newAof, err := NewAOFWriter(w.Filename(), w.FsyncPolicy())
	if err != nil {
		s.UnlockAll()
		return fmt.Errorf("failed to reopen AOF file: %w", err)
	}
	s.aof.Store(newAof)

	s.UnlockAll()

	slog.Info("aof rewrite completed", "path", w.Filename(), "component", "aof")
	return nil
}

// RewriteAOFBackground launches RewriteAOF in a background goroutine.
// If a rewrite is already in progress, the call is ignored. The running
// rewrite is tracked by rewriteWG so graceful shutdown can wait for it.
func (s *Store) RewriteAOFBackground() {
	if !s.aofMu.TryLock() {
		slog.Warn("aof rewrite already in progress, skipping request", "component", "aof")
		return
	}
	s.rewriteWG.Add(1)
	go func() {
		defer s.rewriteWG.Done()
		defer s.aofMu.Unlock()
		if err := s.RewriteAOF(); err != nil {
			slog.Error("background aof rewrite failed", "error", err)
		}
	}()
}

// LockAll acquires a write lock on every shard in ascending order.
// It is used internally to provide atomicity for MULTI/EXEC transactions.
func (s *Store) LockAll() {
	for i := 0; i < NumShards; i++ {
		s.shards[i].mu.Lock()
	}
}

// UnlockAll releases the write lock on every shard in descending order.
// It must be paired with a prior LockAll call.
func (s *Store) UnlockAll() {
	for i := NumShards - 1; i >= 0; i-- {
		s.shards[i].mu.Unlock()
	}
}
