package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"Library-Management-Backend/internal/models"
)

type LoanRepository struct{ db Querier }

func NewLoanRepository(db Querier) *LoanRepository { return &LoanRepository{db: db} }

const loanSelectJoined = `
	SELECT l.id, l.book_id, b.title, l.borrower_id, br.name, l.borrowed_at, l.due_at, l.returned_at, l.closed_at, l.created_at, l.version
	FROM loans l
	JOIN books b ON b.id = l.book_id
	JOIN borrowers br ON br.id = l.borrower_id`

func scanLoan(row interface{ Scan(...any) error }) (models.Loan, error) {
	var l models.Loan
	err := row.Scan(&l.ID, &l.BookID, &l.BookTitle, &l.BorrowerID, &l.BorrowerName,
		&l.BorrowedAt, &l.DueAt, &l.ReturnedAt, &l.ClosedAt, &l.CreatedAt, &l.Version)
	return l, err
}

// Create inserts a new loan row. It does not touch books.available_copies
// — callers (the service layer) are expected to call
// BookRepository.DecrementAvailable in the same Store.WithinTx.
func (r *LoanRepository) Create(ctx context.Context, l *models.Loan) error {
	now := time.Now().UTC()
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO loans (book_id, borrower_id, borrowed_at, due_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		l.BookID, l.BorrowerID, l.BorrowedAt, l.DueAt, now,
	)
	if err != nil {
		if IsForeignKeyViolation(err) {
			return fmt.Errorf("book or borrower: %w", ErrNotFound)
		}
		return fmt.Errorf("insert loan: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("read inserted loan id: %w", err)
	}
	l.ID, l.CreatedAt = id, now
	return nil
}

func (r *LoanRepository) GetByID(ctx context.Context, id int64) (*models.Loan, error) {
	l, err := scanLoan(r.db.QueryRowContext(ctx, loanSelectJoined+` WHERE l.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get loan %d: %w", id, err)
	}
	return &l, nil
}

// LoanFilter narrows List results. Zero values mean "no filter" for that field.
type LoanFilter struct {
	BookID     int64
	BorrowerID int64
	Status     models.LoanStatus // "" means any status
}

func (r *LoanRepository) List(ctx context.Context, filter LoanFilter, limit, offset int) ([]models.Loan, int, error) {
	where := []string{"1 = 1"}
	args := []any{}

	if filter.BookID != 0 {
		where = append(where, "l.book_id = ?")
		args = append(args, filter.BookID)
	}
	if filter.BorrowerID != 0 {
		where = append(where, "l.borrower_id = ?")
		args = append(args, filter.BorrowerID)
	}
	switch filter.Status {
	case models.LoanStatusActive:
		where = append(where, "l.returned_at IS NULL AND l.closed_at IS NULL AND l.due_at >= ?")
		args = append(args, time.Now().UTC())
	case models.LoanStatusOverdue:
		where = append(where, "l.returned_at IS NULL AND l.closed_at IS NULL AND l.due_at < ?")
		args = append(args, time.Now().UTC())
	case models.LoanStatusReturned:
		where = append(where, "l.returned_at IS NOT NULL")
	case models.LoanStatusLost:
		where = append(where, "l.closed_at IS NOT NULL")
	}
	whereClause := strings.Join(where, " AND ")

	var total int
	countQuery := `SELECT COUNT(*) FROM loans l WHERE ` + whereClause
	if err := r.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count loans: %w", err)
	}

	query := loanSelectJoined + ` WHERE ` + whereClause + ` ORDER BY l.id DESC LIMIT ? OFFSET ?`
	rows, err := r.db.QueryContext(ctx, query, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list loans: %w", err)
	}
	defer func() { _ = rows.Close() }()

	loans := make([]models.Loan, 0, limit)
	for rows.Next() {
		l, err := scanLoan(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan loan: %w", err)
		}
		loans = append(loans, l)
	}
	return loans, total, rows.Err()
}

// MarkReturned sets returned_at, but only for a loan that is still open
// and still at the version the caller read. Two guards make this safe
// under a race: returned_at/closed_at IS NULL rejects any loan already in
// a terminal state, while version = ? is the optimistic-concurrency token
// that rejects a request whose snapshot went stale (a concurrent renew,
// return, or closure committed first). Either way the loser affects zero
// rows (or hits a SQLITE_BUSY_SNAPSHOT, see IsSnapshotConflict) instead of
// silently overwriting the original timestamp or crediting a lost copy
// back into the available pool.
func (r *LoanRepository) MarkReturned(ctx context.Context, loanID int64, expectedVersion int64, returnedAt time.Time) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE loans SET returned_at = ?, version = version + 1
		 WHERE id = ? AND returned_at IS NULL AND closed_at IS NULL AND version = ?`,
		returnedAt, loanID, expectedVersion,
	)
	if err != nil {
		return fmt.Errorf("mark loan %d returned: %w", loanID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read rows affected: %w", err)
	}
	if n == 0 {
		// Distinguish "loan doesn't exist" from "loan exists but is no
		// longer open (or moved to a newer version)" — the caller (service
		// layer) maps these to different, more useful error messages.
		if _, getErr := r.GetByID(ctx, loanID); errors.Is(getErr, ErrNotFound) {
			return ErrNotFound
		}
		return ErrLoanNotOpen
	}
	return nil
}

// RenewDue moves the due date to newDueAt, but only while the loan is
// still open and still at the version the caller read. The version
// compare-and-swap is what makes two concurrent renew requests safe: the
// first commit bumps version, so the second's WHERE matches no row (or its
// stale snapshot is rejected with SQLITE_BUSY_SNAPSHOT) and it gets
// ErrLoanNotRenewable instead of silently renewing twice. A renew racing a
// return or a lost-book closure loses for the same reason. The "not yet
// overdue" rule is enforced by the service's pre-check before this runs;
// an overdue loan never reaches this method.
func (r *LoanRepository) RenewDue(ctx context.Context, loanID int64, expectedVersion int64, newDueAt time.Time) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE loans SET due_at = ?, version = version + 1
		 WHERE id = ? AND returned_at IS NULL AND closed_at IS NULL AND version = ?`,
		newDueAt, loanID, expectedVersion,
	)
	if err != nil {
		return fmt.Errorf("renew loan %d: %w", loanID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read rows affected: %w", err)
	}
	if n == 0 {
		if _, getErr := r.GetByID(ctx, loanID); errors.Is(getErr, ErrNotFound) {
			return ErrNotFound
		}
		return ErrLoanNotRenewable
	}
	return nil
}

// MarkLost closes a loan as a lost book, but only while it is still open
// and still at the version the caller read. As with MarkReturned, the open
// state and version guards serialize the terminal transitions: a closure
// racing a return/renew, or a second closure attempt, affects zero rows (or
// trips the stale-snapshot check) and the caller maps that to a conflict.
// It never touches books.available_copies — the lost copy stays out of the
// pool.
func (r *LoanRepository) MarkLost(ctx context.Context, loanID int64, expectedVersion int64, closedAt time.Time) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE loans SET closed_at = ?, version = version + 1
		 WHERE id = ? AND returned_at IS NULL AND closed_at IS NULL AND version = ?`,
		closedAt, loanID, expectedVersion,
	)
	if err != nil {
		return fmt.Errorf("close loan %d as lost: %w", loanID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read rows affected: %w", err)
	}
	if n == 0 {
		if _, getErr := r.GetByID(ctx, loanID); errors.Is(getErr, ErrNotFound) {
			return ErrNotFound
		}
		return ErrLoanNotOpen
	}
	return nil
}

var (
	ErrLoanNotOpen      = errors.New("loan is not open")
	ErrLoanNotRenewable = errors.New("loan cannot be renewed")
)
