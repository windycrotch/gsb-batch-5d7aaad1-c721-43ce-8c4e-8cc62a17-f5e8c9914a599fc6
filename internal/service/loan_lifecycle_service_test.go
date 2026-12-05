package service

import (
	"context"
	"testing"
	"time"

	"Library-Management-Backend/internal/apperror"
	"Library-Management-Backend/internal/models"
	"Library-Management-Backend/internal/repository"
)

// assertCopyInvariant verifies the core counting rule the whole lending
// flow shares. Every physical copy is in exactly one of three buckets:
// on the shelf (available_copies), claimed by an open loan, or gone for
// good (a loan closed as lost — its copy never returns). Hence
//
//	total_copies == available + openLoans + lostLoans
//
// and available_copies can never be negative or exceed total_copies.
func assertCopyInvariant(t *testing.T, store *repository.Store, bookID int64) {
	t.Helper()
	ctx := context.Background()
	book, err := store.Books.GetByID(ctx, bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	loans, _, err := store.Loans.List(ctx, repository.LoanFilter{BookID: bookID}, maxPageSize, 0)
	if err != nil {
		t.Fatalf("list loans: %v", err)
	}
	open, lost := 0, 0
	for _, l := range loans {
		switch {
		case l.ClosedAt != nil:
			lost++ // the physical copy is gone permanently
		case l.ReturnedAt == nil:
			open++
		}
	}
	want := book.TotalCopies - open - lost
	if book.AvailableCopies != want {
		t.Errorf("copy invariant broken: available=%d total=%d openLoans=%d lostLoans=%d (want available=%d)",
			book.AvailableCopies, book.TotalCopies, open, lost, want)
	}
	if book.AvailableCopies < 0 || book.AvailableCopies > book.TotalCopies {
		t.Errorf("available copies out of [0, total]: %d of %d", book.AvailableCopies, book.TotalCopies)
	}
}

// seedOverdueLoan inserts an already-overdue open loan directly through
// the repository (the service's Borrow can't backdate a due date), the
// same way the pre-existing overdue-list test does.
func seedOverdueLoan(t *testing.T, store *repository.Store, bookID, borrowerID int64) *models.Loan {
	t.Helper()
	ctx := context.Background()
	l := &models.Loan{
		BookID:     bookID,
		BorrowerID: borrowerID,
		BorrowedAt: time.Now().UTC().Add(-48 * time.Hour),
		DueAt:      time.Now().UTC().Add(-time.Hour),
	}
	if err := store.Loans.Create(ctx, l); err != nil {
		t.Fatalf("seed overdue loan: %v", err)
	}
	if err := store.Books.DecrementAvailable(ctx, bookID); err != nil {
		t.Fatalf("decrement available copies: %v", err)
	}
	return l
}

// --- Renew ----------------------------------------------------------------

func TestLoanService_Renew_DefaultPeriodAndRecomputedFromNow(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 2)

	// Borrow for 30 days; a default (14-day) renew must then produce a due
	// date ~14 days from *now*, which is earlier than the original 30-day
	// due date — proving renewal recomputes from the current time instead
	// of extending the old due date.
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	originalDue := loan.DueAt

	renewed, err := svc.Loans.Renew(ctx, loan.ID, 0)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.Status(time.Now().UTC()) != models.LoanStatusActive {
		t.Errorf("renewed loan must stay active, got %s", renewed.Status(time.Now().UTC()))
	}
	if !renewed.DueAt.Before(originalDue) {
		t.Errorf("renewal must recompute from now (14d), not extend the old 30d due date: old=%v new=%v",
			originalDue, renewed.DueAt)
	}
	want := time.Now().UTC().Add(DefaultLoanPeriod)
	if delta := renewed.DueAt.Sub(want); delta > 5*time.Second || delta < -5*time.Second {
		t.Errorf("renewed due date %v not within 5s of now+14d (%v)", renewed.DueAt, want)
	}
	if renewed.ReturnedAt != nil || renewed.ClosedAt != nil {
		t.Errorf("renewed loan must remain open: returnedAt=%v closedAt=%v", renewed.ReturnedAt, renewed.ClosedAt)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Renew_CustomPeriod(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 2)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}

	renewed, err := svc.Loans.Renew(ctx, loan.ID, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	want := time.Now().UTC().Add(7 * 24 * time.Hour)
	if delta := renewed.DueAt.Sub(want); delta > 5*time.Second || delta < -5*time.Second {
		t.Errorf("renewed due date %v not within 5s of now+7d (%v)", renewed.DueAt, want)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Renew_DoesNotChangeCopiesOrOtherData(t *testing.T) {
	svc, _ := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 3)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	before, err := svc.Books.Get(ctx, bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}

	if _, err := svc.Loans.Renew(ctx, loan.ID, 0); err != nil {
		t.Fatalf("renew: %v", err)
	}
	after, err := svc.Books.Get(ctx, bookID)
	if err != nil {
		t.Fatalf("get book: %v", err)
	}
	if after.AvailableCopies != before.AvailableCopies {
		t.Errorf("renew must not change available_copies: before=%d after=%d",
			before.AvailableCopies, after.AvailableCopies)
	}

	got, err := svc.Loans.Get(ctx, loan.ID)
	if err != nil {
		t.Fatalf("get loan: %v", err)
	}
	if got.BorrowedAt != loan.BorrowedAt || got.BookID != loan.BookID || got.BorrowerID != loan.BorrowerID {
		t.Errorf("renew must not touch borrowedAt/book/borrower: got %+v", got)
	}
}

func TestLoanService_Renew_RejectsReturnedLoanWithoutChanges(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	if _, err := svc.Loans.Return(ctx, loan.ID); err != nil {
		t.Fatalf("return: %v", err)
	}
	dueBefore := loan.DueAt

	_, err = svc.Loans.Renew(ctx, loan.ID, 0)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 conflict renewing a returned loan, got %v", err)
	}

	got, _ := svc.Loans.Get(ctx, loan.ID)
	if !got.DueAt.Equal(dueBefore) || got.ReturnedAt == nil {
		t.Errorf("failed renew must not change any data: got %+v", got)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Renew_RejectsOverdueLoanWithoutChanges(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan := seedOverdueLoan(t, store, bookID, borrowerID)
	dueBefore := loan.DueAt

	_, err := svc.Loans.Renew(ctx, loan.ID, 0)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 conflict renewing an overdue loan, got %v", err)
	}

	got, _ := svc.Loans.Get(ctx, loan.ID)
	if !got.DueAt.Equal(dueBefore) {
		t.Errorf("failed renew must not move the due date: before=%v after=%v", dueBefore, got.DueAt)
	}
	if got.Status(time.Now().UTC()) != models.LoanStatusOverdue {
		t.Errorf("loan must still be overdue, got %s", got.Status(time.Now().UTC()))
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Renew_RejectsClosedLoanWithoutChanges(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	if _, err := svc.Loans.ReportLost(ctx, loan.ID); err != nil {
		t.Fatalf("report lost: %v", err)
	}

	_, err = svc.Loans.Renew(ctx, loan.ID, 0)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 conflict renewing a closed loan, got %v", err)
	}
	got, _ := svc.Loans.Get(ctx, loan.ID)
	if got.Status(time.Now().UTC()) != models.LoanStatusLost || got.ClosedAt == nil {
		t.Errorf("loan must remain closed/lost, got %+v", got)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Renew_NotFound(t *testing.T) {
	svc, _ := newTestServices(t)
	_, err := svc.Loans.Renew(context.Background(), 9999, 0)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeNotFound {
		t.Errorf("expected 404 not-found, got %v", err)
	}
}

// --- Report lost ----------------------------------------------------------

func TestLoanService_ReportLost_SuccessAndSemantics(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 2)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	before, _ := svc.Books.Get(ctx, bookID)

	lost, err := svc.Loans.ReportLost(ctx, loan.ID)
	if err != nil {
		t.Fatalf("report lost: %v", err)
	}
	if lost.Status(time.Now().UTC()) != models.LoanStatusLost {
		t.Errorf("expected derived status lost, got %s", lost.Status(time.Now().UTC()))
	}
	if lost.ClosedAt == nil || lost.ReturnedAt != nil {
		t.Errorf("expected closedAt set and returnedAt nil, got %+v", lost)
	}
	if lost.BookTitle == "" || lost.BorrowerName == "" {
		t.Errorf("response must carry joined book title and borrower name, got %+v", lost)
	}

	// The lost copy stays claimed: available_copies is untouched.
	after, _ := svc.Books.Get(ctx, bookID)
	if after.AvailableCopies != before.AvailableCopies {
		t.Errorf("lost copy must not return to the pool: before=%d after=%d",
			before.AvailableCopies, after.AvailableCopies)
	}

	// A closed loan counts as neither active nor overdue.
	active, err := svc.Loans.List(ctx, LoanListParams{Status: models.LoanStatusActive})
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	overdue, err := svc.Loans.List(ctx, LoanListParams{Status: models.LoanStatusOverdue})
	if err != nil {
		t.Fatalf("list overdue: %v", err)
	}
	for _, p := range []Page[models.Loan]{active, overdue} {
		for _, l := range p.Items {
			if l.ID == loan.ID {
				t.Errorf("closed loan %d must not appear in active/overdue lists", loan.ID)
			}
		}
	}
	lostPage, err := svc.Loans.List(ctx, LoanListParams{Status: models.LoanStatusLost})
	if err != nil || lostPage.TotalItems != 1 || lostPage.Items[0].ID != loan.ID {
		t.Errorf("loan must be findable under status=lost, got %+v err=%v", lostPage, err)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_ReportLost_RejectsReturnedLoanWithoutChanges(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	if _, err := svc.Loans.Return(ctx, loan.ID); err != nil {
		t.Fatalf("return: %v", err)
	}
	bookAfterReturn, _ := svc.Books.Get(ctx, bookID)

	_, err = svc.Loans.ReportLost(ctx, loan.ID)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 closing a returned loan, got %v", err)
	}

	got, _ := svc.Loans.Get(ctx, loan.ID)
	if got.Status(time.Now().UTC()) != models.LoanStatusReturned || got.ClosedAt != nil {
		t.Errorf("returned loan must stay returned, got %+v", got)
	}
	bookNow, _ := svc.Books.Get(ctx, bookID)
	if bookNow.AvailableCopies != bookAfterReturn.AvailableCopies {
		t.Errorf("rejected closure must not change copies: before=%d after=%d",
			bookAfterReturn.AvailableCopies, bookNow.AvailableCopies)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_ReportLost_RejectsDoubleCloseWithoutChanges(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	first, err := svc.Loans.ReportLost(ctx, loan.ID)
	if err != nil {
		t.Fatalf("first close: %v", err)
	}

	_, err = svc.Loans.ReportLost(ctx, loan.ID)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 on double close, got %v", err)
	}

	got, _ := svc.Loans.Get(ctx, loan.ID)
	if got.ClosedAt == nil || !got.ClosedAt.Equal(*first.ClosedAt) {
		t.Errorf("second close must not overwrite closed_at: first=%v got=%v", first.ClosedAt, got.ClosedAt)
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_ReportLost_NotFound(t *testing.T) {
	svc, _ := newTestServices(t)
	_, err := svc.Loans.ReportLost(context.Background(), 9999)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeNotFound {
		t.Errorf("expected 404 not-found, got %v", err)
	}
}

func TestLoanService_Return_RejectsClosedLoanAndNeverCreditsLostCopy(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)
	loan, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	if _, err := svc.Loans.ReportLost(ctx, loan.ID); err != nil {
		t.Fatalf("report lost: %v", err)
	}
	before, _ := svc.Books.Get(ctx, bookID)

	_, err = svc.Loans.Return(ctx, loan.ID)
	appErr, ok := apperror.As(err)
	if !ok || appErr.Code != apperror.CodeConflict {
		t.Fatalf("expected 409 returning a closed loan, got %v", err)
	}

	// Without the closed_at guard in MarkReturned, this would increment
	// available_copies past total_copies (CHECK violation / over-count).
	after, _ := svc.Books.Get(ctx, bookID)
	if after.AvailableCopies != before.AvailableCopies {
		t.Errorf("lost copy must never be credited back: before=%d after=%d",
			before.AvailableCopies, after.AvailableCopies)
	}
	got, _ := svc.Loans.Get(ctx, loan.ID)
	if got.Status(time.Now().UTC()) != models.LoanStatusLost {
		t.Errorf("loan must remain lost, got %s", got.Status(time.Now().UTC()))
	}
	assertCopyInvariant(t, store, bookID)
}

// --- Full lifecycle counting ---------------------------------------------

func TestLoanService_CopyCountInvariant_AcrossFullLifecycle(t *testing.T) {
	svc, store := newTestServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 4)

	var loans []int64
	for i := 0; i < 4; i++ {
		l, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
		if err != nil {
			t.Fatalf("borrow %d: %v", i, err)
		}
		loans = append(loans, l.ID)
	}
	assertCopyInvariant(t, store, bookID) // 0 available, 4 open

	// Renew one: copies unchanged.
	if _, err := svc.Loans.Renew(ctx, loans[0], 3*24*time.Hour); err != nil {
		t.Fatalf("renew: %v", err)
	}
	assertCopyInvariant(t, store, bookID)

	// Lose one: its copy stays claimed.
	if _, err := svc.Loans.ReportLost(ctx, loans[1]); err != nil {
		t.Fatalf("report lost: %v", err)
	}
	assertCopyInvariant(t, store, bookID)

	// Return one: its copy comes back.
	if _, err := svc.Loans.Return(ctx, loans[2]); err != nil {
		t.Fatalf("return: %v", err)
	}
	assertCopyInvariant(t, store, bookID)

	book, _ := svc.Books.Get(ctx, bookID)
	// 4 total: loans[0] renewed (open), loans[1] lost (copy gone for
	// good), loans[2] returned (copy back), loans[3] open untouched.
	// available = 4 - 2 open - 1 lost = 1.
	if book.AvailableCopies != 1 {
		t.Errorf("expected 1 available copy after renew+lost+return, got %d", book.AvailableCopies)
	}

	// Every terminal transition on the finished loans must now conflict.
	for _, id := range []int64{loans[1], loans[2]} {
		if _, err := svc.Loans.Renew(ctx, id, 0); err == nil {
			t.Errorf("renew of finalized loan %d must fail", id)
		}
		if _, err := svc.Loans.ReportLost(ctx, id); err == nil {
			t.Errorf("re-closing finalized loan %d must fail", id)
		}
		if _, err := svc.Loans.Return(ctx, id); err == nil {
			t.Errorf("returning finalized loan %d must fail", id)
		}
		assertCopyInvariant(t, store, bookID)
	}
}
