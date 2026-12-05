package repository

import (
	"context"
	"testing"
)

func TestOpen_MigratesClosedAtColumn(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	hasColumn, err := columnExists(ctx, db, "loans", "closed_at")
	if err != nil {
		t.Fatalf("check columns: %v", err)
	}
	if !hasColumn {
		t.Error("expected loans.closed_at to exist after migration 0002")
	}

	var recorded int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = '0002_loan_closed_at.sql'`).Scan(&recorded); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if recorded != 1 {
		t.Errorf("expected migration 0002 recorded exactly once, got %d", recorded)
	}
}

func TestApplyMigrations_Idempotent(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Running the whole migration set again against an already-migrated
	// database must be a no-op (every version is already recorded).
	if err := applyMigrations(ctx, db); err != nil {
		t.Errorf("re-applying migrations should be idempotent, got: %v", err)
	}
	var recorded int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = '0002_loan_closed_at.sql'`).Scan(&recorded); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if recorded != 1 {
		t.Errorf("expected a single migration record after re-run, got %d", recorded)
	}
}
