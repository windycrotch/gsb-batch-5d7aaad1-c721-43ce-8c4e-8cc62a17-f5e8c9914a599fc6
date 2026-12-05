package handler_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"Library-Management-Backend/internal/auth"
	"Library-Management-Backend/internal/config"
	"Library-Management-Backend/internal/handler"
	"Library-Management-Backend/internal/models"
	"Library-Management-Backend/internal/repository"
	"Library-Management-Backend/internal/service"
)

// newTestRouterWithStore mirrors newTestRouter but also returns the backing
// store so a test can seed state the HTTP API itself cannot produce (here:
// an already-overdue loan, since Borrow can't backdate a due date).
func newTestRouterWithStore(t *testing.T) (http.Handler, *repository.Store) {
	t.Helper()
	db, err := repository.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := &config.Config{
		Auth: config.AuthConfig{
			JWTSecret:     "test-secret",
			TokenTTL:      time.Hour,
			AdminUsername: "admin",
			AdminPassword: "admin123",
		},
		Security: config.SecurityConfig{
			RateLimitRequests: 1000,
			RateLimitWindow:   time.Minute,
			AllowedOrigins:    "*",
			MaxBodySizeBytes:  1 << 20,
		},
	}
	authenticator, err := auth.NewAuthenticator(cfg.Auth.AdminUsername, cfg.Auth.AdminPassword)
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	store := repository.NewStore(db)
	services := service.New(store)
	h := handler.New(services, authenticator, db, cfg.Auth.JWTSecret, cfg.Auth.TokenTTL)
	return handler.NewRouter(h, cfg), store
}

// TestRenew_OverdueLoanRejected end-to-end proves an overdue loan cannot be
// renewed over HTTP: the service rejects it with 409 and no data changes.
func TestRenew_OverdueLoanRejected(t *testing.T) {
	r, store := newTestRouterWithStore(t)
	ctx := context.Background()
	token := login(t, r)

	author := &models.Author{Name: "Author"}
	if err := store.Authors.Create(ctx, author); err != nil {
		t.Fatalf("create author: %v", err)
	}
	book := &models.Book{Title: "Overdue Book", AuthorID: author.ID, TotalCopies: 1}
	if err := store.Books.Create(ctx, book); err != nil {
		t.Fatalf("create book: %v", err)
	}
	borrower := &models.Borrower{Name: "Reader", Email: "late@example.com"}
	if err := store.Borrowers.Create(ctx, borrower); err != nil {
		t.Fatalf("create borrower: %v", err)
	}
	now := time.Now().UTC()
	overdue := &models.Loan{
		BookID:     book.ID,
		BorrowerID: borrower.ID,
		BorrowedAt: now.Add(-48 * time.Hour),
		DueAt:      now.Add(-time.Hour),
	}
	if err := store.Loans.Create(ctx, overdue); err != nil {
		t.Fatalf("seed overdue loan: %v", err)
	}
	if err := store.Books.DecrementAvailable(ctx, book.ID); err != nil {
		t.Fatalf("claim copy: %v", err)
	}
	dueBefore := overdue.DueAt

	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(overdue.ID)+"/renew", token, nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 renewing an overdue loan, got %d: %s", rr.Code, rr.Body.String())
	}

	got, err := store.Loans.GetByID(ctx, overdue.ID)
	if err != nil {
		t.Fatalf("re-read loan: %v", err)
	}
	if !got.DueAt.Equal(dueBefore) {
		t.Errorf("the rejected renew must not move due_at: before=%v after=%v", dueBefore, got.DueAt)
	}
	if got.Status(time.Now().UTC()) != models.LoanStatusOverdue {
		t.Errorf("loan must remain overdue, got %s", got.Status(time.Now().UTC()))
	}
}
