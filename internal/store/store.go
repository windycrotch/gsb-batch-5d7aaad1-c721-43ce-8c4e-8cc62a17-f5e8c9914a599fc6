// Package store opens a node's Stoolap database. One connection does every
// write, so a node is the single writer of its own queue.
//
// Stoolap has no BLOB type, no TEXT PRIMARY KEY and no INSERT OR IGNORE/REPLACE,
// so kv values are text (JSON), text keys are UNIQUE columns and
// upserts use ON CONFLICT.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const schema = `
CREATE TABLE IF NOT EXISTS kv (k TEXT NOT NULL UNIQUE, v TEXT NOT NULL);

CREATE TABLE IF NOT EXISTS tasks (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  tags TEXT NOT NULL,
  deps TEXT NOT NULL,
  priority INTEGER NOT NULL DEFAULT 0,
  inputs TEXT NOT NULL,
  scope TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0,
  allow_subtasks INTEGER NOT NULL DEFAULT 0,
  parent_owner TEXT NOT NULL DEFAULT '',
  parent_task TEXT NOT NULL DEFAULT '',
  depth INTEGER NOT NULL DEFAULT 0,
  feedback TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  claimed_by TEXT NOT NULL DEFAULT '',
  attempt INTEGER NOT NULL DEFAULT 0,
  lease_until INTEGER NOT NULL DEFAULT 0,
  claimed_at INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT '',
  question TEXT NOT NULL DEFAULT '',
  submission TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS stale_results (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL,
  attempt INTEGER NOT NULL,
  worker TEXT NOT NULL,
  submission TEXT NOT NULL,
  at INTEGER NOT NULL,
  UNIQUE (task_id, attempt, worker)
);

-- Receipts of both roles: work this node gave (owner = self) and did (worker = self).
CREATE TABLE IF NOT EXISTS receipts (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  owner TEXT NOT NULL,
  task_id TEXT NOT NULL,
  worker TEXT NOT NULL,
  envelope TEXT NOT NULL,
  at INTEGER NOT NULL,
  UNIQUE (owner, task_id)
);

-- Work this node took from other owners, and the outbox of its results.
CREATE TABLE IF NOT EXISTS jobs (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  owner TEXT NOT NULL,
  task_id TEXT NOT NULL,
  attempt INTEGER NOT NULL,
  grant_env TEXT NOT NULL,
  status TEXT NOT NULL,
  submission TEXT NOT NULL DEFAULT '',
  feedback TEXT NOT NULL DEFAULT '',
  tries INTEGER NOT NULL DEFAULT 0,
  next_try INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  UNIQUE (owner, task_id)
);

-- Members this node has seen prove the network's secret: their own name and
-- the addresses they last told (a hint for reconnecting after a restart).
CREATE TABLE IF NOT EXISTS peers (
  node_key TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL DEFAULT '',
  addrs TEXT NOT NULL DEFAULT '[]',
  last_seen INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT ''
);

-- Workers that handed a task of this node's queue back unfinished, with their
-- reason. The queue does not give the task to them again until the owner
-- reopens it.
CREATE TABLE IF NOT EXISTS releases (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL,
  worker TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL,
  UNIQUE (task_id, worker)
);

CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  task TEXT NOT NULL DEFAULT '',
  peer TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL
);
`

// dsn turns a file path into a Stoolap file DSN. Every write is synced
// (sync_mode=full): the queue holds leases and signed receipts.
func dsn(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return slashPathDSN(filepath.ToSlash(abs))
}

// slashPathDSN makes the DSN from an absolute path with "/" separators. It
// does not look at the OS, so every OS can test the Windows rules.
//
// Stoolap takes the text after "file://", up to the first "?", as the path.
// So a Windows path stays C:/dir: with a leading "/" it would be /C:/dir,
// which Windows rejects (os error 123). A UNC path is already
// //server/share/dir.
//
// Stoolap takes the path as written: it does not undo %-escapes, so an
// escaped "Application Support" would put the database in a folder named
// "Application%20Support". A "?" or "#" would end the path early.
func slashPathDSN(p string) (string, error) {
	if strings.ContainsAny(p, "?#") {
		return "", fmt.Errorf("store: the path %q has a ? or #, which a database path cannot have", filepath.FromSlash(p))
	}
	return "file://" + p + "?sync_mode=full", nil
}

// Open opens (and creates) the database at path.
func Open(path string) (*sql.DB, error) {
	return OpenLog(path, nil)
}

// OpenLog is Open with a log. A failure of the database's WAL goes to it;
// after one, the database opens again by itself (see reopener).
func OpenLog(path string, logf func(format string, args ...any)) (*sql.DB, error) {
	if err := useLibrary(); err != nil {
		return nil, err
	}
	name, err := dsn(path)
	if err != nil {
		return nil, err
	}
	r, err := newReopener(name, logf, openStoolap)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(r)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Get reads a kv value.
func Get(db *sql.DB, key string) ([]byte, bool, error) {
	var v string
	err := db.QueryRow(`SELECT v FROM kv WHERE k=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(v), true, nil
}

// Set writes a kv value. Values are text (the node stores JSON here).
func Set(db *sql.DB, key string, v []byte) error {
	_, err := db.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		key, string(v))
	return err
}

// Event appends to the node's event log.
func Event(db *sql.DB, at int64, kind, task, peer, detail string) {
	_, _ = db.Exec(`INSERT INTO events (kind, task, peer, detail, at) VALUES (?, ?, ?, ?, ?)`, kind, task, peer, detail, at)
}
