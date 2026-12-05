// Package state implements resumable, per-query collection progress for historical
// event collection.
//
// Progress is tracked at block granularity: for every query the store remembers
// the last block whose events have all been successfully handed to the configured
// outputs. Progress can only move forward and is independent between queries.
//
// The on-disk representation is a single JSON file per apollo config directory,
// updated atomically (write to a temp file + rename) so that a crash can never
// leave a partially written progress file behind.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/chainbound/apollo/log"
)

const (
	// progressFileName is the file the progress is persisted in, relative to
	// the apollo config directory.
	progressFileName = "progress.json"
	// tempFileName is the temporary file used for atomic writes.
	tempFileName = "progress.json.tmp"
	// corruptFileName is where an unparseable progress file is moved aside.
	corruptFileName = "progress.json.corrupt"

	// flushInterval defines how often pending (in-memory) progress is flushed
	// to disk. It bounds the number of blocks that have to be re-collected
	// after a hard process kill (as opposed to a graceful shutdown).
	flushInterval = time.Second
)

// ErrProgressRollback is returned when a caller tries to confirm a block that is
// older than the block already confirmed for the query. Progress is only allowed
// to move forward.
var ErrProgressRollback = errors.New("progress can only move forward")

// QueryProgress is the persisted progress for a single query.
type QueryProgress struct {
	// LastConfirmedBlock is the last block whose events have all been
	// successfully written to every configured output. A value of 0 means
	// nothing has been confirmed yet (the very first block still has to run).
	LastConfirmedBlock uint64 `json:"last_confirmed_block"`
	// StartBlock and EndBlock describe the range the progress belongs to. They
	// are stored for observability and sanity checks on resume.
	StartBlock uint64 `json:"start_block"`
	EndBlock   uint64 `json:"end_block"`
	// UpdatedAt is the last time this entry was confirmed, as a Unix timestamp.
	UpdatedAt int64 `json:"updated_at"`
}

// fileFormat is the on-disk JSON layout of the progress file.
type fileFormat struct {
	// Version allows future migrations of the file format.
	Version int `json:"version"`
	// Queries maps a stable query identity (see QueryIdentity) to its progress.
	Queries map[string]QueryProgress `json:"queries"`
}

// Store keeps track of per-query collection progress. It is safe for concurrent
// use: multiple queries can confirm blocks at the same time.
type Store struct {
	mu sync.Mutex

	dir       string
	filePath  string
	tmpPath   string
	now       func() time.Time
	logger    zerolog.Logger
	queries   map[string]QueryProgress
	dirty     bool
	closeOnce sync.Once
	closed    chan struct{}
}

// OpenStore opens (or creates) the progress store inside dir. A corrupt progress
// file does not fail startup: it is moved aside and collection starts fresh,
// because failing the whole run would be strictly worse than re-collecting
// blocks that were already written (the outputs handle re-collection safely).
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating progress directory: %w", err)
	}

	s := &Store{
		dir:      dir,
		filePath: filepath.Join(dir, progressFileName),
		tmpPath:  filepath.Join(dir, tempFileName),
		now:      time.Now,
		logger:   log.NewLogger("state"),
		queries:  make(map[string]QueryProgress),
		closed:   make(chan struct{}),
	}

	if err := s.load(); err != nil {
		return nil, err
	}

	go s.flushLoop()

	return s, nil
}

// load reads the progress file into memory. A missing file is fine and simply
// means no progress has been recorded yet.
func (s *Store) load() error {
	data, err := os.ReadFile(s.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reading progress file: %w", err)
	}

	var f fileFormat
	if err := json.Unmarshal(data, &f); err != nil {
		// Move the corrupt file aside instead of overwriting it silently, so
		// it remains available for forensics.
		corruptPath := filepath.Join(s.dir, corruptFileName)
		if renameErr := os.Rename(s.filePath, corruptPath); renameErr != nil {
			s.logger.Warn().Err(renameErr).Msg("could not move corrupt progress file aside")
		} else {
			s.logger.Warn().Str("moved_to", corruptPath).Msg("corrupt progress file found, starting with empty progress")
		}

		return nil
	}

	if f.Queries != nil {
		s.queries = f.Queries
	}

	return nil
}

// flushLoop periodically persists pending progress. A short interval bounds the
// re-collection window after a hard kill while keeping disk writes cheap.
func (s *Store) flushLoop() {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.closed:
			return
		case <-ticker.C:
			if err := s.Flush(); err != nil {
				s.logger.Error().Err(err).Msg("flushing progress")
			}
		}
	}
}

// Get returns the persisted progress for the given query key. If nothing has
// been recorded yet, the zero value (LastConfirmedBlock == 0) is returned.
func (s *Store) Get(key string) QueryProgress {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.queries[key]
}

// LastConfirmed returns only the last confirmed block for the query, or 0 when
// no progress has been recorded yet. It is the narrow accessor used by the
// runner while scanning a range.
func (s *Store) LastConfirmed(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.queries[key].LastConfirmedBlock
}

// Confirm marks block as fully collected for the query: every event of the
// block has been successfully written to every configured output.
//
// Progress is strictly monotonic: confirming an older block than the one
// already recorded returns ErrProgressRollback and leaves the stored value
// untouched. rangeStart/rangeEnd are stored alongside the block for
// observability on the next run.
func (s *Store) Confirm(key string, block, rangeStart, rangeEnd uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.queries[key]
	if ok && block < current.LastConfirmedBlock {
		return fmt.Errorf("%w: query=%s stored=%d attempted=%d", ErrProgressRollback, key, current.LastConfirmedBlock, block)
	}

	// Nothing to do when re-confirming the same block.
	if ok && block == current.LastConfirmedBlock {
		return nil
	}

	s.queries[key] = QueryProgress{
		LastConfirmedBlock: block,
		StartBlock:         rangeStart,
		EndBlock:           rangeEnd,
		UpdatedAt:          s.now().Unix(),
	}
	s.dirty = true

	return nil
}

// Flush atomically persists any pending progress to disk. It is safe to call
// concurrently and when there is nothing to write.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.flushLocked()
}

// flushLocked writes the current in-memory state to disk atomically: the JSON is
// written to a temp file, synced and then renamed over the real file. On both
// Unix and Windows rename replaces the destination, so a reader either sees the
// old complete file or the new complete file, never a partial one.
func (s *Store) flushLocked() error {
	if !s.dirty {
		return nil
	}

	f := fileFormat{Version: 1, Queries: s.queries}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling progress: %w", err)
	}

	tmp, err := os.OpenFile(s.tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("opening temp progress file: %w", err)
	}

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing temp progress file: %w", err)
	}

	// Sync to disk before the rename so the replacement is durable.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("syncing temp progress file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp progress file: %w", err)
	}

	if err := os.Rename(s.tmpPath, s.filePath); err != nil {
		return fmt.Errorf("replacing progress file: %w", err)
	}

	s.dirty = false
	return nil
}

// Close stops the background flusher, flushes any pending progress and returns
// the first flush error encountered. It is safe to call multiple times.
func (s *Store) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.closed)
		err = s.Flush()
	})

	return err
}
