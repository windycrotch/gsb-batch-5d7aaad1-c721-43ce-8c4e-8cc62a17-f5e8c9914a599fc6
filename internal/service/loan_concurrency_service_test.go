package service

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"Library-Management-Backend/internal/apperror"
	"Library-Management-Backend/internal/models"
	"Library-Management-Backend/internal/repository"
)

// These tests exercise the service under concurrent requests. Two layers of
// protection are at work:
//
//   - SQLite serializes writers (a single database write lock). With the
//     production one-connection pool there is no overlap at all; a larger
//     pool (newMulticonnServices) lets transactions open concurrently, but
//     their writes still commit one at a time.
//   - Every state transition is an optimistic-concurrency check on the
//     loan's version plus its open-state timestamps. The deterministic
//     "two transactions share a snapshot, only one can commit" case is
//     covered directly in the repository package
//     (TestLoanRepository_OCC_*), where transaction boundaries can be
//     controlled precisely. Here the focus is the service-level contract:
//     no internal errors leak out, terminal transitions happen at most
//     once, and the copy count always stays consistent.

type raceOutcome struct {
	won  bool
	code apperror.Code // "" on success
}

func runConcurrent(n int, action func(iter int) error) []raceOutcome {
	outcomes := make([]raceOutcome, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			if err := action(i); err != nil {
				if appErr, ok := apperror.As(err); ok {
					outcomes[i] = raceOutcome{won: false, code: appErr.Code}
					return
				}
				outcomes[i] = raceOutcome{won: false, code: apperror.CodeInternal}
				return
			}
			outcomes[i] = raceOutcome{won: true}
		}(i)
	}
	wg.Wait()
	return outcomes
}

// newMulticonnServices opens a file-backed database with a real connection
// pool so concurrent requests hold open transactions at the same instant.
// In-memory SQLite can't do this: each connection would get its own
// independent database.
func newMulticonnServices(t *testing.T) (*Services, *repository.Store) {
	t.Helper()
	f, err := os.CreateTemp("", "loan-race-*.db")
	if err != nil {
		t.Fatalf("temp db: %v", err)
	}
	path := f.Name()
	_ = f.Close()
	t.Cleanup(func() { _ = os.Remove(path) })

	db, err := repository.OpenWithMaxConns(context.Background(), path, 8)
	if err != nil {
		t.Fatalf("open multi-connection db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := repository.NewStore(db)
	return New(store), store
}

func countOutcomes(outcomes []raceOutcome) (winners, conflicts, other int) {
	for _, o := range outcomes {
		switch {
		case o.won:
			winners++
		case o.code == apperror.CodeConflict:
			conflicts++
		default:
			other++
		}
	}
	return winners, conflicts, other
}

func seedLoanForRace(t *testing.T, svc *Services, totalCopies int) (bookID, borrowerID, loanID int64) {
	t.Helper()
	bookID, borrowerID = seedBookAndBorrower(t, svc, totalCopies)
	loan, err := svc.Loans.Borrow(context.Background(), bookID, borrowerID, 0)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	return bookID, borrowerID, loan.ID
}

// assertNoInternalErrors guarantees contention never surfaces as a 500:
// every request must either succeed or receive a clean 409 conflict.
func assertNoInternalErrors(t *testing.T, outcomes []raceOutcome) {
	t.Helper()
	for i, o := range outcomes {
		if !o.won && o.code != apperror.CodeConflict {
			t.Errorf("request %d: expected success or 409, got code %q", i, o.code)
		}
	}
}

// Renew is a repeatable, non-terminal action. Under serialized writers each
// request that reaches the conditional UPDATE with a current version is a
// valid renewal, so all of them may apply; what matters is that the loan
// stays a single active loan, no internal error is returned, and the copy
// count never moves. The strict single-winner snapshot case is proven
// deterministically in TestLoanRepository_OCC_RenewRace_OneWinner.

func TestLoanService_Concurrent_RenewRenew_SerializedPool(t *testing.T) {
	svc, store := newTestServices(t)
	testRenewRenew(t, svc, store)
}

func TestLoanService_Concurrent_RenewRenew_ConnectionPool(t *testing.T) {
	svc, store := newMulticonnServices(t)
	testRenewRenew(t, svc, store)
}

func testRenewRenew(t *testing.T, svc *Services, store *repository.Store) {
	t.Helper()
	ctx := context.Background()
	bookID, _, loanID := seedLoanForRace(t, svc, 2)

	outcomes := runConcurrent(8, func(int) error {
		_, err := svc.Loans.Renew(ctx, loanID, 21*24*time.Hour)
		return err
	})
	assertNoInternalErrors(t, outcomes)

	got, _ := svc.Loans.Get(ctx, loanID)
	if got.Status(time.Now().UTC()) != models.LoanStatusActive {
		t.Errorf("loan must stay active after the renew race, got %s", got.Status(time.Now().UTC()))
	}
	if got.ReturnedAt != nil || got.ClosedAt != nil {
		t.Errorf("renewals must not finalize the loan")
	}
	// The version must equal the number of successful renewals — proving no
	// update was lost or double-applied.
	winners, _, _ := countOutcomes(outcomes)
	if got.Version != int64(winners) {
		t.Errorf("version (%d) must match the number of successful renewals (%d)", got.Version, winners)
	}
	assertCopyInvariant(t, store, bookID)
}

// Closing a loan is terminal: no matter how many requests race, exactly one
// closes it and every other gets a 409. This holds on both pool shapes.

func TestLoanService_Concurrent_LostLost_SerializedPool(t *testing.T) {
	svc, store := newTestServices(t)
	testLostLost(t, svc, store)
}

func TestLoanService_Concurrent_LostLost_ConnectionPool(t *testing.T) {
	svc, store := newMulticonnServices(t)
	testLostLost(t, svc, store)
}

func testLostLost(t *testing.T, svc *Services, store *repository.Store) {
	t.Helper()
	ctx := context.Background()
	bookID, _, loanID := seedLoanForRace(t, svc, 2)

	outcomes := runConcurrent(8, func(int) error {
		_, err := svc.Loans.ReportLost(ctx, loanID)
		return err
	})
	winners, conflicts, other := countOutcomes(outcomes)
	if winners != 1 || other != 0 {
		t.Errorf("expected exactly 1 closure and the rest 409, got winners=%d conflicts=%d other=%d",
			winners, conflicts, other)
	}

	got, _ := svc.Loans.Get(ctx, loanID)
	if got.Status(time.Now().UTC()) != models.LoanStatusLost {
		t.Errorf("loan must be lost after the closure race, got %s", got.Status(time.Now().UTC()))
	}
	if got.Version != 1 {
		t.Errorf("a single closure must bump the version exactly once, got %d", got.Version)
	}
	assertCopyInvariant(t, store, bookID)
}

// pairRace runs two different actions concurrently and returns their errors.
func pairRace(a, b func() error) (errA, errB error) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errA = a() }()
	go func() { defer wg.Done(); errB = b() }()
	wg.Wait()
	return errA, errB
}

func assertExactlyOneSucceeds(t *testing.T, errA, errB error, labelA, labelB string) {
	t.Helper()
	if (errA == nil) == (errB == nil) {
		t.Fatalf("exactly one of %s/%s must win: %sErr=%v %sErr=%v",
			labelA, labelB, labelA, errA, labelB, errB)
	}
	for label, err := range map[string]error{labelA: errA, labelB: errB} {
		if err != nil {
			if appErr, ok := apperror.As(err); !ok || appErr.Code != apperror.CodeConflict {
				t.Errorf("the losing %s must get a 409 conflict, got %v", label, err)
			}
		}
	}
}

func TestLoanService_Concurrent_RenewReturn(t *testing.T) {
	svc, store := newMulticonnServices(t)
	ctx := context.Background()
	bookID, _, loanID := seedLoanForRace(t, svc, 2)

	renewErr, returnErr := pairRace(
		func() error { _, e := svc.Loans.Renew(ctx, loanID, 0); return e },
		func() error { _, e := svc.Loans.Return(ctx, loanID); return e },
	)
	// Renewal is non-terminal, so under full serialization both may apply
	// (renew first, return second on the still-open loan); under a genuine
	// snapshot overlap one gets a 409. Every outcome must be a clean
	// success/409 — never a 500 — and must agree with the final state.
	for label, err := range map[string]error{"renew": renewErr, "return": returnErr} {
		if err != nil {
			if appErr, ok := apperror.As(err); !ok || appErr.Code != apperror.CodeConflict {
				t.Errorf("the losing %s must get a 409, got %v", label, err)
			}
		}
	}

	got, _ := svc.Loans.Get(ctx, loanID)
	switch got.Status(time.Now().UTC()) {
	case models.LoanStatusActive:
		// Only possible if the renewal applied and the return lost.
		if renewErr != nil || returnErr == nil {
			t.Errorf("active final state requires renew success + return conflict, got renewErr=%v returnErr=%v",
				renewErr, returnErr)
		}
	case models.LoanStatusReturned:
		if returnErr != nil {
			t.Errorf("returned final state requires a successful return, got returnErr=%v", returnErr)
		}
	default:
		t.Fatalf("unexpected final status %s", got.Status(time.Now().UTC()))
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Concurrent_RenewLost(t *testing.T) {
	svc, store := newMulticonnServices(t)
	ctx := context.Background()
	bookID, _, loanID := seedLoanForRace(t, svc, 2)

	renewErr, lostErr := pairRace(
		func() error { _, e := svc.Loans.Renew(ctx, loanID, 0); return e },
		func() error { _, e := svc.Loans.ReportLost(ctx, loanID); return e },
	)
	for label, err := range map[string]error{"renew": renewErr, "lost": lostErr} {
		if err != nil {
			if appErr, ok := apperror.As(err); !ok || appErr.Code != apperror.CodeConflict {
				t.Errorf("the losing %s must get a 409, got %v", label, err)
			}
		}
	}

	got, _ := svc.Loans.Get(ctx, loanID)
	switch got.Status(time.Now().UTC()) {
	case models.LoanStatusActive:
		if renewErr != nil || lostErr == nil {
			t.Errorf("active final state requires renew success + lost conflict, got renewErr=%v lostErr=%v",
				renewErr, lostErr)
		}
	case models.LoanStatusLost:
		if lostErr != nil {
			t.Errorf("lost final state requires a successful closure, got lostErr=%v", lostErr)
		}
	default:
		t.Fatalf("unexpected final status %s", got.Status(time.Now().UTC()))
	}
	assertCopyInvariant(t, store, bookID)
}

func TestLoanService_Concurrent_LostReturn(t *testing.T) {
	svc, store := newMulticonnServices(t)
	ctx := context.Background()
	bookID, _, loanID := seedLoanForRace(t, svc, 1)

	lostErr, returnErr := pairRace(
		func() error { _, e := svc.Loans.ReportLost(ctx, loanID); return e },
		func() error { _, e := svc.Loans.Return(ctx, loanID); return e },
	)
	assertExactlyOneSucceeds(t, lostErr, returnErr, "lost", "return")

	got, _ := svc.Loans.Get(ctx, loanID)
	book, _ := svc.Books.Get(ctx, bookID)
	switch got.Status(time.Now().UTC()) {
	case models.LoanStatusLost:
		// Lost wins: the copy is gone, so it must never return to the pool.
		if book.AvailableCopies != 0 {
			t.Errorf("a lost loan must keep the copy claimed, available=%d", book.AvailableCopies)
		}
	case models.LoanStatusReturned:
		// Return wins: the copy is back on the shelf exactly once.
		if book.AvailableCopies != 1 {
			t.Errorf("a returned loan must restore exactly one copy, available=%d", book.AvailableCopies)
		}
	default:
		t.Fatalf("unexpected final status %s", got.Status(time.Now().UTC()))
	}
	assertCopyInvariant(t, store, bookID)
}

// TestLoanService_Concurrent_BorrowLastCopy proves the shared copy-counting
// rule under contention: many simultaneous borrows of the last copy produce
// exactly one loan and the rest 409, with available_copies at zero, never
// negative.
func TestLoanService_Concurrent_BorrowLastCopy(t *testing.T) {
	svc, store := newMulticonnServices(t)
	ctx := context.Background()
	bookID, borrowerID := seedBookAndBorrower(t, svc, 1)

	outcomes := runConcurrent(6, func(int) error {
		_, err := svc.Loans.Borrow(ctx, bookID, borrowerID, 0)
		return err
	})
	winners, conflicts, other := countOutcomes(outcomes)
	if winners != 1 || other != 0 {
		t.Errorf("expected exactly 1 borrow and the rest 409, got winners=%d conflicts=%d other=%d",
			winners, conflicts, other)
	}

	book, _ := svc.Books.Get(ctx, bookID)
	if book.AvailableCopies != 0 {
		t.Errorf("the last copy must be claimed exactly once, available=%d", book.AvailableCopies)
	}
	loans, total, err := store.Loans.List(ctx, repository.LoanFilter{BookID: bookID}, maxPageSize, 0)
	if err != nil {
		t.Fatalf("list loans: %v", err)
	}
	if total != 1 || len(loans) != 1 {
		t.Errorf("expected exactly one loan for the single copy, got %d", total)
	}
	assertCopyInvariant(t, store, bookID)
}
