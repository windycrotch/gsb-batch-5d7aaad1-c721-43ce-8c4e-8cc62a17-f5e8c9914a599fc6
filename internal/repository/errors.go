package repository

import (
	"errors"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// IsSnapshotConflict reports whether err is SQLite's "the database snapshot
// is stale" write rejection. Under DEFERRED transactions in WAL mode, a
// connection that started its transaction (and took a read snapshot) before
// another connection committed cannot upgrade to a write lock once the
// database has moved on: SQLite returns SQLITE_BUSY_SNAPSHOT (extended code
// 517, primary code SQLITE_BUSY = 5). The loan service treats this as a
// lost optimistic-concurrency race and maps it to a 409, exactly like a
// conditional UPDATE that affects zero rows.
func IsSnapshotConflict(err error) bool {
	if err == nil {
		return false
	}
	var driverErr *sqlite.Error
	if errors.As(err, &driverErr) {
		switch driverErr.Code() {
		case sqlite3.SQLITE_BUSY_SNAPSHOT, sqlite3.SQLITE_BUSY:
			return true
		}
	}
	// Fallback for wrapped/stringified errors that no longer carry the
	// concrete driver type. The modernc driver renders SQLITE_BUSY_SNAPSHOT
	// as "database is locked (517)".
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY_SNAPSHOT") ||
		strings.Contains(msg, "database is locked (517)")
}
