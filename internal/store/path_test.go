package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A path with a space (macOS "Application Support", a Windows user name) must
// hold the database itself, not a sibling folder with %20 in its name.
func TestOpenInAFolderWithASpace(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "Application Support", "node.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no database at %s: %v", path, err)
	}
	if _, err := os.Stat(filepath.Join(base, "Application%20Support")); err == nil {
		t.Fatal("the database went to a folder named Application%20Support")
	}
}

// The DSN holds the absolute path as written after "file://": /dir on macOS
// and Linux, C:/dir or //server/share/dir on Windows. With a leading "/"
// Stoolap would open /C:/dir, and Windows rejects that name (os error 123).
// slashPathDSN does not look at the OS, so these cases run on every OS.
func TestDSNHoldsTheAbsolutePath(t *testing.T) {
	cases := map[string]string{
		"/data/node.db":          "file:///data/node.db?sync_mode=full",
		"C:/data/node.db":        "file://C:/data/node.db?sync_mode=full",
		"//server/share/node.db": "file:////server/share/node.db?sync_mode=full",
	}
	for path, want := range cases {
		got, err := slashPathDSN(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

// dsn makes the path absolute and gives it "/" separators before
// slashPathDSN sees it.
func TestDSNOfThisOS(t *testing.T) {
	path := `/data/node.db`
	want := "file:///data/node.db?sync_mode=full"
	if runtime.GOOS == "windows" {
		path = `C:\data\node.db`
		want = "file://C:/data/node.db?sync_mode=full"
	}
	got, err := dsn(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%s: got %q, want %q", path, got, want)
	}
}

func TestDSNRejectsQuestionMark(t *testing.T) {
	if _, err := dsn(filepath.Join(t.TempDir(), "a?b", "node.db")); err == nil {
		t.Fatal("a path with ? was accepted")
	}
}

// A database from an earlier version opens and migrates: the new columns and
// the outbox table appear, a stale result keeps a verdict, and a result that
// was waiting to be delivered is carried into the outbox.
func TestAnOlderDatabaseMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Undo what the current schema made: drop the outbox and the new
	// columns' values, as an earlier version would have left them.
	old := `
DROP TABLE outbox;
CREATE TABLE stale_old (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT, attempt INTEGER, worker TEXT, submission TEXT, at INTEGER);
ALTER TABLE stale_results DROP COLUMN verdict;
ALTER TABLE tasks DROP COLUMN submitted_at;
INSERT INTO jobs (owner, task_id, attempt, grant_env, status, submission, tries, next_try, updated_at)
 VALUES ('o', 't', 1, '{}', 'outbox', '{}', 2, 0, 5);
`
	if _, err := db.Exec(old); err != nil {
		t.Skipf("this Stoolap build cannot drop a column: %v", err)
	}
	db.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("opening an older database: %v", err)
	}
	defer db2.Close()
	// A row written under the new schema gets the default verdict.
	if _, err := db2.Exec(`INSERT INTO stale_results (task_id, attempt, worker, submission, at) VALUES ('t', 1, 'w', '{}', 9)`); err != nil {
		t.Fatal(err)
	}
	var verdict string
	if err := db2.QueryRow(`SELECT verdict FROM stale_results WHERE task_id='t' AND attempt=1 AND worker='w'`).Scan(&verdict); err != nil {
		t.Fatalf("the verdict of a stale result after migration: %v", err)
	}
	if verdict != "stale" {
		t.Fatalf("a stale result got the verdict %q", verdict)
	}
	var n int
	if err := db2.QueryRow(`SELECT COUNT(*) FROM outbox WHERE task_id='t' AND attempt=1`).Scan(&n); err != nil {
		t.Fatalf("the outbox after migration: %v", err)
	}
	if n != 1 {
		t.Fatalf("%d outbox rows carried over, want 1", n)
	}
}
