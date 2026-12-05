package service

import (
	"context"
	"errors"
	"time"

	"Library-Management-Backend/internal/apperror"
	"Library-Management-Backend/internal/models"
	"Library-Management-Backend/internal/repository"
)

type LoanService struct{ store *repository.Store }

func NewLoanService(store *repository.Store) *LoanService { return &LoanService{store: store} }

// DefaultLoanPeriod is used when a Borrow request doesn't specify one.
const DefaultLoanPeriod = 14 * 24 * time.Hour

// Borrow checks out one copy of a book to a borrower. Decrementing the
// book's available_copies and inserting the Loan row happen in a single
// transaction: if either fails, neither is left committed — there's no
// window where a copy looks claimed but no loan record exists (or vice
// versa).
func (s *LoanService) Borrow(ctx context.Context, bookID, borrowerID int64, loanPeriod time.Duration) (*models.Loan, error) {
	if loanPeriod <= 0 {
		loanPeriod = DefaultLoanPeriod
	}

	var loan *models.Loan
	err := s.store.WithinTx(ctx, func(tx *repository.Store) error {
		if _, err := tx.Books.GetByID(ctx, bookID); err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperror.NotFound("book")
			}
			return apperror.Internal(err)
		}
		if _, err := tx.Borrowers.GetByID(ctx, borrowerID); err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperror.NotFound("borrower")
			}
			return apperror.Internal(err)
		}

		if err := tx.Books.DecrementAvailable(ctx, bookID); err != nil {
			if errors.Is(err, repository.ErrNoCopiesAvailable) {
				return apperror.Conflict("no copies of this book are currently available")
			}
			// A stale snapshot under concurrent borrows means another
			// request claimed the copy first — from this caller's point of
			// view the outcome is the same as "no copy left": a 409, never
			// a 500. The whole transaction rolls back, so no count is lost.
			if repository.IsSnapshotConflict(err) {
				return apperror.Conflict("no copies of this book are currently available")
			}
			return apperror.Internal(err)
		}

		now := time.Now().UTC()
		l := &models.Loan{
			BookID:     bookID,
			BorrowerID: borrowerID,
			BorrowedAt: now,
			DueAt:      now.Add(loanPeriod),
		}
		if err := tx.Loans.Create(ctx, l); err != nil {
			return apperror.Internal(err)
		}

		// Re-read through the transaction so the returned Loan carries
		// the joined book title / borrower name, same shape as every
		// other Loan the API returns.
		joined, err := tx.Loans.GetByID(ctx, l.ID)
		if err != nil {
			return apperror.Internal(err)
		}
		loan = joined
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loan, nil
}

// Return marks a loan as returned and releases its copy back to the
// catalog, atomically for the same reason Borrow is atomic.
func (s *LoanService) Return(ctx context.Context, loanID int64) (*models.Loan, error) {
	var loan *models.Loan
	err := s.store.WithinTx(ctx, func(tx *repository.Store) error {
		existing, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperror.NotFound("loan")
			}
			return apperror.Internal(err)
		}

		if err := tx.Loans.MarkReturned(ctx, loanID, existing.Version, time.Now().UTC()); err != nil {
			return mapLoanTransitionError(ctx, tx, loanID, err)
		}

		if err := tx.Books.IncrementAvailable(ctx, existing.BookID); err != nil {
			return apperror.Internal(err)
		}

		joined, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			return apperror.Internal(err)
		}
		loan = joined
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loan, nil
}

// Renew extends an open, non-overdue loan's due date. The new due date is
// computed from the current time (not added on top of the old due date),
// and the loan stays active with its copy still claimed — available_copies
// is never touched. Everything happens in one transaction so a renew
// racing a return or a lost-book closure is decided by the conditional
// UPDATE inside RenewDue: exactly one action commits, the other rolls back
// with a conflict.
func (s *LoanService) Renew(ctx context.Context, loanID int64, loanPeriod time.Duration) (*models.Loan, error) {
	if loanPeriod <= 0 {
		loanPeriod = DefaultLoanPeriod
	}

	var loan *models.Loan
	err := s.store.WithinTx(ctx, func(tx *repository.Store) error {
		existing, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperror.NotFound("loan")
			}
			return apperror.Internal(err)
		}

		// Fail fast with a precise reason. This read is inside the
		// transaction; the conditional UPDATE below is what actually
		// enforces the rule under a race. Overdue mirrors
		// Loan.Status(): a due date exactly equal to now is still active.
		if existing.ReturnedAt != nil || existing.ClosedAt != nil {
			return apperror.Conflict("loan has already been finalized and cannot be renewed")
		}
		now := time.Now().UTC()
		if now.After(existing.DueAt) {
			return apperror.Conflict("overdue loans cannot be renewed")
		}

		if err := tx.Loans.RenewDue(ctx, loanID, existing.Version, now.Add(loanPeriod)); err != nil {
			return mapLoanTransitionError(ctx, tx, loanID, err)
		}

		joined, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			return apperror.Internal(err)
		}
		loan = joined
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loan, nil
}

// ReportLost closes an open loan as a lost book. The loan becomes a
// terminal "lost" state that no longer counts as active or overdue, and
// its copy is deliberately not returned to the available pool — the
// physical book is gone, so available_copies must stay exactly where it
// was. A second closure, or a closure of an already-returned loan, is
// rejected without changing anything (including the copy count).
func (s *LoanService) ReportLost(ctx context.Context, loanID int64) (*models.Loan, error) {
	var loan *models.Loan
	err := s.store.WithinTx(ctx, func(tx *repository.Store) error {
		existing, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			if errors.Is(err, repository.ErrNotFound) {
				return apperror.NotFound("loan")
			}
			return apperror.Internal(err)
		}

		if err := tx.Loans.MarkLost(ctx, loanID, existing.Version, time.Now().UTC()); err != nil {
			return mapLoanTransitionError(ctx, tx, loanID, err)
		}
		// Deliberately no IncrementAvailable: the lost copy never goes
		// back on the shelf.

		joined, err := tx.Loans.GetByID(ctx, loanID)
		if err != nil {
			return apperror.Internal(err)
		}
		loan = joined
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loan, nil
}

// mapLoanTransitionError converts the errors the conditional loan UPDATEs
// return into the API's typed errors, re-reading the loan to distinguish
// 404 (gone) from 409 (exists, wrong state or lost the concurrency race).
func mapLoanTransitionError(ctx context.Context, tx *repository.Store, loanID int64, err error) error {
	switch {
	case errors.Is(err, repository.ErrNotFound):
		return apperror.NotFound("loan")
	case repository.IsSnapshotConflict(err):
		// Another transaction committed first and invalidated this
		// transaction's snapshot. This is a lost race, not a server fault:
		// the whole transaction rolls back and the caller gets a 409.
		return apperror.Conflict("the loan was modified by a concurrent request; retry the operation")
	case errors.Is(err, repository.ErrLoanNotRenewable):
		// The pre-check said renewable, but the version CAS lost a race —
		// report the loan's actual current state back to the caller.
		if current, getErr := tx.Loans.GetByID(ctx, loanID); getErr == nil {
			if current.ReturnedAt != nil || current.ClosedAt != nil {
				return apperror.Conflict("loan has already been finalized and cannot be renewed")
			}
			return apperror.Conflict("the loan was modified by a concurrent request and cannot be renewed")
		}
		return apperror.Conflict("loan cannot be renewed")
	case errors.Is(err, repository.ErrLoanNotOpen):
		if current, getErr := tx.Loans.GetByID(ctx, loanID); getErr == nil {
			if current.ClosedAt != nil {
				return apperror.Conflict("loan has already been closed as a lost book")
			}
			if current.ReturnedAt != nil {
				return apperror.Conflict("loan has already been returned")
			}
			// Still open but at a newer version: a concurrent transition won.
			return apperror.Conflict("the loan was modified by a concurrent request; retry the operation")
		}
		return apperror.Conflict("loan is not open")
	default:
		return apperror.Internal(err)
	}
}

func (s *LoanService) Get(ctx context.Context, id int64) (*models.Loan, error) {
	l, err := s.store.Loans.GetByID(ctx, id)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, apperror.NotFound("loan")
	}
	if err != nil {
		return nil, apperror.Internal(err)
	}
	return l, nil
}

type LoanListParams struct {
	BookID     int64
	BorrowerID int64
	Status     models.LoanStatus
	Page       int
	PageSize   int
}

func (s *LoanService) List(ctx context.Context, p LoanListParams) (Page[models.Loan], error) {
	limit, offset, page, pageSize := normalizePage(p.Page, p.PageSize)
	filter := repository.LoanFilter{BookID: p.BookID, BorrowerID: p.BorrowerID, Status: p.Status}
	loans, total, err := s.store.Loans.List(ctx, filter, limit, offset)
	if err != nil {
		return Page[models.Loan]{}, apperror.Internal(err)
	}
	return newPage(loans, page, pageSize, total), nil
}
