package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = store.Close() })

	return store
}

func TestConfirmAndGet(t *testing.T) {
	store := newTestStore(t)
	const key = "q1"

	if got := store.LastConfirmed(key); got != 0 {
		t.Fatalf("expected zero progress, got %d", got)
	}

	if err := store.Confirm(key, 10, 1, 100); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	if got := store.LastConfirmed(key); got != 10 {
		t.Fatalf("expected confirmed block 10, got %d", got)
	}

	got := store.Get(key)
	if got.LastConfirmedBlock != 10 || got.StartBlock != 1 || got.EndBlock != 100 || got.UpdatedAt == 0 {
		t.Fatalf("unexpected progress entry: %+v", got)
	}
}

func TestProgressIsMonotonic(t *testing.T) {
	store := newTestStore(t)
	const key = "q1"

	if err := store.Confirm(key, 10, 1, 100); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	// Re-confirming the same block is a no-op, not an error.
	if err := store.Confirm(key, 10, 1, 100); err != nil {
		t.Fatalf("re-confirming same block should succeed, got: %v", err)
	}

	// Going backwards is rejected.
	err := store.Confirm(key, 9, 1, 100)
	if !errors.Is(err, ErrProgressRollback) {
		t.Fatalf("expected ErrProgressRollback, got %v", err)
	}

	if got := store.LastConfirmed(key); got != 10 {
		t.Fatalf("progress changed after rejected rollback: %d", got)
	}

	// Going forward still works.
	if err := store.Confirm(key, 11, 1, 100); err != nil {
		t.Fatalf("Confirm forward: %v", err)
	}

	if got := store.LastConfirmed(key); got != 11 {
		t.Fatalf("expected 11, got %d", got)
	}
}

func TestQueriesAreIndependent(t *testing.T) {
	store := newTestStore(t)

	if err := store.Confirm("q1", 10, 1, 100); err != nil {
		t.Fatalf("Confirm q1: %v", err)
	}

	if err := store.Confirm("q2", 5, 1, 100); err != nil {
		t.Fatalf("Confirm q2: %v", err)
	}

	// Failing q2's next block must not touch q1.
	err := store.Confirm("q2", 4, 1, 100)
	if !errors.Is(err, ErrProgressRollback) {
		t.Fatalf("expected rollback error for q2, got %v", err)
	}

	if got := store.LastConfirmed("q1"); got != 10 {
		t.Fatalf("q1 progress changed after q2 error: %d", got)
	}

	if got := store.LastConfirmed("q2"); got != 5 {
		t.Fatalf("q2 expected 5, got %d", got)
	}

	if got := store.LastConfirmed("unknown"); got != 0 {
		t.Fatalf("unknown query should have zero progress, got %d", got)
	}
}

func TestProgressPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()

	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	if err := store.Confirm("q1", 42, 1, 100); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen: progress must have survived on disk.
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	if got := reopened.LastConfirmed("q1"); got != 42 {
		t.Fatalf("expected persisted progress 42, got %d", got)
	}

	// The on-disk file must be valid JSON in the documented format.
	data, err := os.ReadFile(filepath.Join(dir, progressFileName))
	if err != nil {
		t.Fatalf("reading progress file: %v", err)
	}

	var f fileFormat
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("progress file is not valid JSON: %v", err)
	}

	if f.Version != 1 || f.Queries["q1"].LastConfirmedBlock != 42 {
		t.Fatalf("unexpected file contents: %+v", f)
	}
}

func TestNoTempFileLeftBehind(t *testing.T) {
	dir := t.TempDir()

	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	if err := store.Confirm("q1", 1, 1, 10); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, tempFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file should be renamed away, stat err = %v", err)
	}
}

func TestCorruptFileMovedAside(t *testing.T) {
	dir := t.TempDir()

	// Write garbage where the progress file should be.
	if err := os.WriteFile(filepath.Join(dir, progressFileName), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("writing corrupt file: %v", err)
	}

	store, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore should survive corrupt file: %v", err)
	}
	defer store.Close()

	if got := store.LastConfirmed("q1"); got != 0 {
		t.Fatalf("corrupt file must yield empty progress, got %d", got)
	}

	// The corrupt file should have been moved aside for forensics.
	if _, err := os.Stat(filepath.Join(dir, corruptFileName)); err != nil {
		t.Fatalf("corrupt file not moved aside: %v", err)
	}

	// And a fresh write should work from the clean slate.
	if err := store.Confirm("q1", 7, 1, 10); err != nil {
		t.Fatalf("Confirm after corruption: %v", err)
	}

	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func TestFlushWithoutChanges(t *testing.T) {
	store := newTestStore(t)

	// A flush with nothing pending must not create the file.
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	if _, err := os.Stat(filepath.Join(store.dir, progressFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no file expected before first confirm, stat err = %v", err)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	store := newTestStore(t)

	if err := store.Confirm("q1", 3, 1, 10); err != nil {
		t.Fatalf("Confirm: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("second Close should be a no-op, got: %v", err)
	}
}
