package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"Library-Management-Backend/internal/models"
)

// seedOpenLoan creates a book with totalCopies copies, a borrower, and an
// open (not returned, not closed) loan whose due date is dueIn from now,
// and claims one copy so available_copies matches the loan count.
func seedOpenLoan(t *testing.T, store *Store, totalCopies int, dueIn time.Duration) (*models.Book, *models.Loan) {
	t.Helper()
	ctx := context.Background()
	author := seedAuthor(t, store, "Author")
	book := &models.Book{Title: "Book", AuthorID: author.ID, TotalCopies: totalCopies}
	if err := store.Books.Create(ctx, book); err != nil {
		t.Fatalf("create book: %v", err)
	}
	// Unique email per seeded loan (borrowers.email has a UNIQUE index).
	borrower := seedBorrower(t, store, fmt.Sprintf("borrower-%d@example.com", book.ID))
	now := time.Now().UTC()
	loan := &models.Loan{
		BookID:     book.ID,
		BorrowerID: borrower.ID,
		BorrowedAt: now,
		DueAt:      now.Add(dueIn),
	}
	if err := store.Loans.Create(ctx, loan); err != nil {
		t.Fatalf("create loan: %v", err)
	}
	if err := store.Books.DecrementAvailable(ctx, book.ID); err != nil {
		t.Fatalf("decrement available copies: %v", err)
	}
	return book, loan
}

func TestLoanRepository_RenewDue_Success(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)

	newDue := time.Now().UTC().Add(21 * 24 * time.Hour)
	if err := store.Loans.RenewDue(ctx, loan.ID, loan.Version, newDue); err != nil {
		t.Fatalf("RenewDue failed: %v", err)
	}

	got, err := store.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if !got.DueAt.Equal(newDue) {
		t.Errorf("expected due date updated to %v, got %v", newDue, got.DueAt)
	}
	if got.Version != loan.Version+1 {
		t.Errorf("expected version bumped to %d, got %d", loan.Version+1, got.Version)
	}
	if got.ReturnedAt != nil || got.ClosedAt != nil {
		t.Errorf("renewed loan must stay open, got returnedAt=%v closedAt=%v", got.ReturnedAt, got.ClosedAt)
	}
}

func TestLoanRepository_RenewDue_NotFound(t *testing.T) {
	store := newTestDB(t)
	err := store.Loans.RenewDue(context.Background(), 9999, 0, time.Now().Add(time.Hour))
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound for a nonexistent loan, got %v", err)
	}
}

func TestLoanRepository_RenewDue_RejectsReturnedLoan(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	if err := store.Loans.MarkReturned(ctx, loan.ID, loan.Version, time.Now().UTC()); err != nil {
		t.Fatalf("mark returned: %v", err)
	}

	// Even presenting the original (now stale) version must be rejected.
	err := store.Loans.RenewDue(ctx, loan.ID, loan.Version, time.Now().UTC().Add(24*time.Hour))
	if !errors.Is(err, ErrLoanNotRenewable) {
		t.Errorf("expected ErrLoanNotRenewable for a returned loan, got %v", err)
	}
}

func TestLoanRepository_RenewDue_RejectsClosedLoan(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	if err := store.Loans.MarkLost(ctx, loan.ID, loan.Version, time.Now().UTC()); err != nil {
		t.Fatalf("mark lost: %v", err)
	}

	err := store.Loans.RenewDue(ctx, loan.ID, loan.Version, time.Now().UTC().Add(24*time.Hour))
	if !errors.Is(err, ErrLoanNotRenewable) {
		t.Errorf("expected ErrLoanNotRenewable for a closed loan, got %v", err)
	}
}

func TestLoanRepository_RenewDue_StaleVersionLosesTheRace(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	staleVersion := loan.Version

	// First renew wins, bumps the version...
	firstDue := time.Now().UTC().Add(14 * 24 * time.Hour)
	if err := store.Loans.RenewDue(ctx, loan.ID, staleVersion, firstDue); err != nil {
		t.Fatalf("first renew failed: %v", err)
	}
	// ...a concurrent renewer presenting the same old version must now
	// affect zero rows instead of renewing a second time.
	err := store.Loans.RenewDue(ctx, loan.ID, staleVersion, time.Now().UTC().Add(30*24*time.Hour))
	if !errors.Is(err, ErrLoanNotRenewable) {
		t.Errorf("expected ErrLoanNotRenewable on a stale version, got %v", err)
	}

	got, err := store.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if !got.DueAt.Equal(firstDue) {
		t.Errorf("the losing renew must not overwrite due_at, got %v want %v", got.DueAt, firstDue)
	}

	// A sequential renew reads the fresh version and still succeeds.
	if err := store.Loans.RenewDue(ctx, loan.ID, got.Version, time.Now().UTC().Add(7*24*time.Hour)); err != nil {
		t.Errorf("a sequential renew with the current version must succeed, got %v", err)
	}
}

func TestLoanRepository_MarkLost_Success(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	book, loan := seedOpenLoan(t, store, 2, 7*24*time.Hour)
	// Re-read: seedOpenLoan already claimed one copy, so the creation
	// snapshot's AvailableCopies is stale here.
	before, err := store.Books.GetByID(ctx, book.ID)
	if err != nil {
		t.Fatalf("get book before closure: %v", err)
	}
	availableBefore := before.AvailableCopies
	closedAt := time.Now().UTC()

	if err := store.Loans.MarkLost(ctx, loan.ID, loan.Version, closedAt); err != nil {
		t.Fatalf("MarkLost failed: %v", err)
	}
	got, err := store.Loans.GetByID(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if got.ClosedAt == nil || !got.ClosedAt.Equal(closedAt) {
		t.Errorf("expected closed_at=%v, got %v", closedAt, got.ClosedAt)
	}
	if got.Version != loan.Version+1 {
		t.Errorf("expected version bumped to %d, got %d", loan.Version+1, got.Version)
	}
	if got.ReturnedAt != nil {
		t.Errorf("a lost loan must not also be marked returned")
	}
	if got.Status(time.Now().UTC()) != models.LoanStatusLost {
		t.Errorf("expected derived status lost, got %s", got.Status(time.Now().UTC()))
	}

	// The repository never touches copies itself, but assert the count the
	// service relies on is unchanged by the closure.
	updatedBook, err := store.Books.GetByID(ctx, book.ID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if updatedBook.AvailableCopies != availableBefore {
		t.Errorf("closing a lost loan must not change available_copies: before=%d after=%d",
			availableBefore, updatedBook.AvailableCopies)
	}
}

func TestLoanRepository_MarkLost_NotFound(t *testing.T) {
	store := newTestDB(t)
	if err := store.Loans.MarkLost(context.Background(), 9999, 0, time.Now().UTC()); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestLoanRepository_MarkLost_RejectsReturnedAndDoubleClose(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, returnedLoan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	if err := store.Loans.MarkReturned(ctx, returnedLoan.ID, returnedLoan.Version, time.Now().UTC()); err != nil {
		t.Fatalf("mark returned: %v", err)
	}
	if err := store.Loans.MarkLost(ctx, returnedLoan.ID, returnedLoan.Version, time.Now().UTC()); !errors.Is(err, ErrLoanNotOpen) {
		t.Errorf("closing a returned loan: expected ErrLoanNotOpen, got %v", err)
	}

	_, openLoan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	if err := store.Loans.MarkLost(ctx, openLoan.ID, openLoan.Version, time.Now().UTC()); err != nil {
		t.Fatalf("first close failed: %v", err)
	}
	// The second close presents the stale version and must affect no rows.
	if err := store.Loans.MarkLost(ctx, openLoan.ID, openLoan.Version, time.Now().UTC()); !errors.Is(err, ErrLoanNotOpen) {
		t.Errorf("second close: expected ErrLoanNotOpen, got %v", err)
	}
}

func TestLoanRepository_MarkReturned_RejectsClosedLoan(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	_, loan := seedOpenLoan(t, store, 1, 7*24*time.Hour)
	if err := store.Loans.MarkLost(ctx, loan.ID, loan.Version, time.Now().UTC()); err != nil {
		t.Fatalf("mark lost: %v", err)
	}
	// A closed (lost) loan must never be returnable — otherwise the lost
	// copy would be incorrectly credited back to available_copies.
	if err := store.Loans.MarkReturned(ctx, loan.ID, loan.Version, time.Now().UTC()); !errors.Is(err, ErrLoanNotOpen) {
		t.Errorf("returning a closed loan: expected ErrLoanNotOpen, got %v", err)
	}
}

func TestLoanRepository_List_FilterExcludesClosedFromActiveAndOverdue(t *testing.T) {
	store := newTestDB(t)
	ctx := context.Background()
	author := seedAuthor(t, store, "Author")
	book := &models.Book{Title: "Book", AuthorID: author.ID, TotalCopies: 4}
	if err := store.Books.Create(ctx, book); err != nil {
		t.Fatalf("create book: %v", err)
	}
	borrower := seedBorrower(t, store, "borrower@example.com")
	now := time.Now().UTC()

	createLoan := func(dueAt time.Time) *models.Loan {
		l := &models.Loan{BookID: book.ID, BorrowerID: borrower.ID, BorrowedAt: now, DueAt: dueAt}
		if err := store.Loans.Create(ctx, l); err != nil {
			t.Fatalf("create loan: %v", err)
		}
		if err := store.Books.DecrementAvailable(ctx, book.ID); err != nil {
			t.Fatalf("decrement: %v", err)
		}
		return l
	}
	active := createLoan(now.Add(24 * time.Hour))
	overdue := createLoan(now.Add(-24 * time.Hour))
	lostActiveLike := createLoan(now.Add(24 * time.Hour))
	lostOverdueLike := createLoan(now.Add(-48 * time.Hour))
	if err := store.Loans.MarkLost(ctx, lostActiveLike.ID, lostActiveLike.Version, now); err != nil {
		t.Fatalf("close first lost loan: %v", err)
	}
	if err := store.Loans.MarkLost(ctx, lostOverdueLike.ID, lostOverdueLike.Version, now); err != nil {
		t.Fatalf("close second lost loan: %v", err)
	}

	assertOnlyID := func(status models.LoanStatus, wantID int64) {
		t.Helper()
		results, total, err := store.Loans.List(ctx, LoanFilter{Status: status}, 10, 0)
		if err != nil {
			t.Fatalf("list status=%s: %v", status, err)
		}
		if total != 1 || len(results) != 1 || results[0].ID != wantID {
			t.Errorf("status=%s: expected only loan %d, got total=%d results=%+v", status, wantID, total, results)
		}
	}
	assertOnlyID(models.LoanStatusActive, active.ID)
	assertOnlyID(models.LoanStatusOverdue, overdue.ID)

	lost, total, err := store.Loans.List(ctx, LoanFilter{Status: models.LoanStatusLost}, 10, 0)
	if err != nil {
		t.Fatalf("list lost: %v", err)
	}
	if total != 2 || len(lost) != 2 {
		t.Errorf("expected 2 lost loans, got total=%d len=%d", total, len(lost))
	}

	all, total, err := store.Loans.List(ctx, LoanFilter{}, 10, 0)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if total != 4 || len(all) != 4 {
		t.Errorf("expected all 4 loans with no filter, got total=%d len=%d", total, len(all))
	}
}
