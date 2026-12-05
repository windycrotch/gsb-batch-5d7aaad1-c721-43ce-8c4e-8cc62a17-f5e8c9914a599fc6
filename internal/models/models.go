// Package models defines the library's domain entities. They are plain
// structs — no ORM tags, no framework coupling — so the same types flow
// unchanged from the repository layer through to JSON responses.
package models

import (
	"encoding/json"
	"time"
)

// Author is a book's author. One author can have many books.
type Author struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Bio       string    `json:"bio,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Book is a title in the catalog. TotalCopies/AvailableCopies model a
// real library shelf — a title can have multiple physical copies, unlike
// a single "isBorrowed bool" which only ever supports exactly one copy.
type Book struct {
	ID              int64     `json:"id"`
	ISBN            string    `json:"isbn"`
	Title           string    `json:"title"`
	AuthorID        int64     `json:"authorId"`
	AuthorName      string    `json:"authorName,omitempty"` // populated by joined reads, ignored on writes
	Genre           string    `json:"genre,omitempty"`
	PublishedYear   int       `json:"publishedYear,omitempty"`
	TotalCopies     int       `json:"totalCopies"`
	AvailableCopies int       `json:"availableCopies"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// Borrower is a library member who can check out books.
type Borrower struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	Email          string    `json:"email"`
	Phone          string    `json:"phone,omitempty"`
	MembershipDate time.Time `json:"membershipDate"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// LoanStatus is the derived state of a Loan — never stored directly, always
// computed from ReturnedAt/DueAt so it can never drift out of sync with them.
type LoanStatus string

const (
	LoanStatusActive   LoanStatus = "active"
	LoanStatusOverdue  LoanStatus = "overdue"
	LoanStatusReturned LoanStatus = "returned"
	LoanStatusLost     LoanStatus = "lost"
)

// Loan is a single checkout of one copy of a Book by a Borrower.
type Loan struct {
	ID           int64      `json:"id"`
	BookID       int64      `json:"bookId"`
	BookTitle    string     `json:"bookTitle,omitempty"` // populated by joined reads
	BorrowerID   int64      `json:"borrowerId"`
	BorrowerName string     `json:"borrowerName,omitempty"` // populated by joined reads
	BorrowedAt   time.Time  `json:"borrowedAt"`
	DueAt        time.Time  `json:"dueAt"`
	ReturnedAt   *time.Time `json:"returnedAt,omitempty"`
	ClosedAt     *time.Time `json:"closedAt,omitempty"` // set when the loan is closed as a lost book
	CreatedAt    time.Time  `json:"createdAt"`

	// Version is the optimistic-concurrency token, not part of the public
	// JSON shape. Every state transition (renew/return/close) bumps it, and
	// conditional UPDATEs only match the version the caller read, so two
	// requests racing from the same snapshot can't both succeed.
	Version int64 `json:"-"`
}

// Status derives the loan's current state. Doing this as a method rather
// than a stored column means a loan can never be "returned" in the
// database while its ReturnedAt is somehow nil, "lost" while ClosedAt is
// nil, or "overdue" after being finalized — there is exactly one source
// of truth (ReturnedAt, ClosedAt, DueAt). A closed (lost) loan is a
// terminal state: it is never reported as active or overdue even though
// its due date may have passed.
func (l Loan) Status(now time.Time) LoanStatus {
	switch {
	case l.ReturnedAt != nil:
		return LoanStatusReturned
	case l.ClosedAt != nil:
		return LoanStatusLost
	case now.After(l.DueAt):
		return LoanStatusOverdue
	default:
		return LoanStatusActive
	}
}

// MarshalJSON includes the derived Status alongside the stored fields,
// computed fresh at serialization time — so API responses never need
// clients to reimplement the active/overdue/returned/lost logic
// themselves from raw timestamps, and the value can never drift from
// Status().
func (l Loan) MarshalJSON() ([]byte, error) {
	type alias Loan
	return json.Marshal(struct {
		alias
		Status LoanStatus `json:"status"`
	}{alias: alias(l), Status: l.Status(time.Now().UTC())})
}
