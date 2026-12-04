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
