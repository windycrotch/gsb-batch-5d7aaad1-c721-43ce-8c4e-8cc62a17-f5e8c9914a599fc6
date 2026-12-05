package repository

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// openMulticonnFileDB opens a file-backed database with a real connection
// pool so two transactions can hold open snapshots at the same instant.
// newTestDB uses an in-memory database (one connection per database), which
// cannot reproduce cross-connection snapshot races.
func openMulticonnFileDB(t *testing.T, conns int) *Store {
	t.Helper()
	db, err := OpenWithMaxConns(context.Background(), filepath.Join(t.TempDir(), "race.db"), conns)
	if err != nil {
		t.Fatalf("open multi-connection db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db)
}

// TestLoanRepository_OCC_RenewRace_OneWinner deterministically reproduces
// the "two requests renew the same loan at the same time" interleaving
// without relying on goroutine timing: both transactions open and read the
// same original version, the first commits its renewal, and the second's
// stale version must then be rejected. This is the guarantee behind the
// service's 409-on-conflict behavior.
func TestLoanRepository_OCC_RenewRace_OneWinner(t *testing.T) {
	store := openMulticonnFileDB(t, 4)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	staleVersion := loan.Version

	txA, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin txA: %v", err)
	}
	txStoreA := newStoreFrom(store.db, txA)
	readA, err := txStoreA.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("txA read: %v", err)
	}
	if readA.Version != staleVersion {
		t.Fatalf("txA expected version %d, got %d", staleVersion, readA.Version)
	}

	// A separate connection commits a renewal while txA is still open.
	if err := store.Loans.RenewDue(ctx, loan.ID, staleVersion, time.Now().UTC().Add(14*24*time.Hour)); err != nil {
		t.Fatalf("committing renewal: %v", err)
	}

	// txA now presents the version it read before the other commit. Under
	// WAL snapshot isolation this is either a 0-row conditional update or a
	// SQLITE_BUSY_SNAPSHOT — both must be surfaced, never silently succeed.
	err = txStoreA.Loans.RenewDue(ctx, loan.ID, staleVersion, time.Now().UTC().Add(30*24*time.Hour))
	_ = txA.Rollback()
	switch {
	case errors.Is(err, ErrLoanNotRenewable):
	case IsSnapshotConflict(err):
	default:
		t.Fatalf("the stale renewer must be rejected (ErrLoanNotRenewable or snapshot conflict), got %v", err)
	}

	got, err := store.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if got.Version != staleVersion+1 {
		t.Errorf("exactly one renewal must commit: expected version %d, got %d", staleVersion+1, got.Version)
	}
}

// TestLoanRepository_OCC_ReturnVsLostRace_OneWinner proves the two
// terminal transitions are mutually exclusive even when both transactions
// read the same open loan snapshot: the first to commit wins, the other is
// rejected, so the lost copy can never be credited back to the pool (which
// a double transition would do).
func TestLoanRepository_OCC_ReturnVsLostRace_OneWinner(t *testing.T) {
	store := openMulticonnFileDB(t, 4)
	ctx := context.Background()
	book, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	staleVersion := loan.Version

	txReturn, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin return tx: %v", err)
	}
	returnStore := newStoreFrom(store.db, txReturn)
	if _, err := returnStore.Loans.GetByID(ctx, loan.ID); err != nil {
		t.Fatalf("return tx read: %v", err)
	}

	// The lost-book closure commits first on another connection.
	if err := store.Loans.MarkLost(ctx, loan.ID, staleVersion, time.Now().UTC()); err != nil {
		t.Fatalf("mark lost: %v", err)
	}

	// The return, holding the stale open-loan snapshot, must now fail.
	err = returnStore.Loans.MarkReturned(ctx, loan.ID, staleVersion, time.Now().UTC())
	_ = txReturn.Rollback()
	switch {
	case errors.Is(err, ErrLoanNotOpen):
	case IsSnapshotConflict(err):
	default:
		t.Fatalf("the stale return must be rejected after a closure, got %v", err)
	}

	got, _ := store.Loans.GetByID(ctx, loan.ID)
	if got.Status(time.Now().UTC()) != "lost" {
		t.Errorf("loan must remain lost, got %s", got.Status(time.Now().UTC()))
	}
	updatedBook, _ := store.Books.GetByID(ctx, book.ID)
	if updatedBook.AvailableCopies != 0 {
		t.Errorf("the lost copy must never be credited back, available=%d", updatedBook.AvailableCopies)
	}
}

// TestLoanRepository_OCC_SequentialTransitionsStillWork guards against the
// version guard being too strict: non-overlapping operations read the fresh
// version and keep succeeding (renew, then renew again, then return).
func TestLoanRepository_OCC_SequentialTransitionsStillWork(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)

	cur, err := store.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := store.Loans.RenewDue(ctx, cur.ID, cur.Version, time.Now().UTC().Add(10*24*time.Hour)); err != nil {
		t.Fatalf("first sequential renew: %v", err)
	}
	cur, _ = store.Loans.GetByID(ctx, cur.ID)
	if err := store.Loans.RenewDue(ctx, cur.ID, cur.Version, time.Now().UTC().Add(20*24*time.Hour)); err != nil {
		t.Fatalf("second sequential renew: %v", err)
	}
	cur, _ = store.Loans.GetByID(ctx, cur.ID)
	if err := store.Loans.MarkReturned(ctx, cur.ID, cur.Version, time.Now().UTC()); err != nil {
		t.Fatalf("sequential return: %v", err)
	}
	final, _ := store.Loans.GetByID(ctx, cur.ID)
	if final.Status(time.Now().UTC()) != "returned" {
		t.Errorf("expected returned after sequential transitions, got %s", final.Status(time.Now().UTC()))
	}
	if final.Version != 3 {
		t.Errorf("expected three version bumps (0->3), got %d", final.Version)
	}
}
