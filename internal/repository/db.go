// Package repository is the data-access layer: plain database/sql
// against SQLite (pure-Go modernc.org/sqlite driver — no CGO, so the
// binary builds and runs anywhere without a C toolchain). No ORM: every
// query is explicit SQL, which keeps them inspectable and means there's
// never a mystery about what actually hits the database.
package repository

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed migrations/0001_init.sql
var initSchema string

// migrationFiles are versioned schema changes applied in filename order
// after the embedded 0001 base schema. Each runs at most once per
// database — applied versions are remembered in schema_migrations, so
// reopening an existing database is a no-op for migrations already run.
//
//go:embed migrations/0002_loan_closed_at.sql
var migration0002LoanClosedAt string

var migrationFiles = map[string]string{
	"0002_loan_closed_at.sql": migration0002LoanClosedAt,
}

// busyTimeoutMillis is how long a connection blocked on a database lock
// waits before returning SQLITE_BUSY (see PRAGMA busy_timeout). Long enough
// to ride out normal write-lock contention without making a genuinely
// wedged client wait indefinitely.
const busyTimeoutMillis = 10000

// Open opens (creating if necessary) the SQLite database at path, applies
// the embedded schema idempotently, and tunes pragmas for a server
// workload (WAL so readers don't block on a writer, a busy timeout so
// concurrent writers retry instead of failing immediately with
// SQLITE_BUSY, and foreign key enforcement, which SQLite leaves off by
// default unless explicitly enabled per-connection).
//
// Transactions stay DEFERRED (SQLite's default): each begins as a read
// snapshot and only takes a write lock on its first write. The loan
// service's conditional UPDATEs are optimistic concurrency checks — they
// carry the row version (and the open-state timestamps) the caller read.
// If another transaction commits first, the snapshot is stale and SQLite
// rejects the write with SQLITE_BUSY_SNAPSHOT (or it affects zero rows),
// which the service maps to a 409. That is what guarantees that of two
// requests racing the same loan, exactly one takes effect.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	return openWithMaxConns(ctx, path, 1)
}

// OpenWithMaxConns is Open with an explicit connection-pool cap. It exists
// for tests that need genuinely overlapping transactions (the production
// default of 1 fully serializes them, which cannot exercise the
// optimistic-concurrency conflict path): a multi-connection pool against a
// file-backed database makes two transactions hold open snapshots at the
// same instant. Production callers should keep using Open.
func OpenWithMaxConns(ctx context.Context, path string, maxOpenConns int) (*sql.DB, error) {
	return openWithMaxConns(ctx, path, maxOpenConns)
}

func openWithMaxConns(ctx context.Context, path string, maxOpenConns int) (*sql.DB, error) {
	dsn := sqliteDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	if maxOpenConns < 1 {
		maxOpenConns = 1
	}
	// SQLite has a single writer; the production default of 1 removes
	// pool-level contention entirely. Tests raise it deliberately.
	db.SetMaxOpenConns(maxOpenConns)

	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA journal_mode = WAL;",
		fmt.Sprintf("PRAGMA busy_timeout = %d;", busyTimeoutMillis),
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("set pragma %q: %w", p, err)
		}
	}

	if _, err := db.ExecContext(ctx, initSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	if err := applyMigrations(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	return db, nil
}

// sqliteDSN builds a file: URI carrying the per-connection settings every
// pooled connection needs. They cannot be set once on one connection —
// database/sql opens fresh connections lazily and each SQLite connection
// starts with default pragmas — so they ride along in the DSN, which the
// driver applies to every connection it creates. The two _pragma keys are
// repeated deliberately: the driver iterates the full slice of values,
// whereas url.Values.Encode would collapse duplicate keys.
//
// _txlock=deferred keeps transactions read-only until their first write so
// the optimistic-concurrency checks can detect a stale snapshot (see Open).
func sqliteDSN(path string) string {
	// ":memory:" isn't a valid file: URI authority on its own; use the
	// named in-memory form so the query parameters still parse.
	if path == ":memory:" {
		path = "file::memory:"
	} else if !strings.HasPrefix(path, "file:") {
		path = "file:///" + url.PathEscape(strings.ReplaceAll(path, "\\", "/"))
	}
	return path + "?_txlock=deferred" +
		"&_pragma=" + url.QueryEscape(fmt.Sprintf("busy_timeout(%d)", busyTimeoutMillis)) +
		"&_pragma=" + url.QueryEscape("foreign_keys(ON)")
}

// applyMigrations runs every embedded versioned migration whose version
// hasn't been recorded in schema_migrations, in filename order. The bookkeeping
// table and each migration land in one transaction, so a failure midway
// leaves the database at the previous version rather than half-migrated —
// the next Open simply retries the unfinished migration.
func applyMigrations(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	names := make([]string, 0, len(migrationFiles))
	for name := range migrationFiles {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		var exists int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, name).Scan(&exists); err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if exists > 0 {
			continue
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, migrationFiles[name]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version) VALUES (?)`, name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

// columnExists reports whether table has a column of the given name. It
// exists for tests that need to assert the migrated shape directly.
func columnExists(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+strings.ReplaceAll(table, ";", "")+`)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}
