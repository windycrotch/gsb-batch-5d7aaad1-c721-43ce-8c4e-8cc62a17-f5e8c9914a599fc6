package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"imece/internal/p2p"
)

// A node that crashed leaves its local.json but not its lock: the folder is
// free again. One that runs holds the lock, also against this same program.
func TestTheLockTellsARunningNode(t *testing.T) {
	dir := t.TempDir()
	if Running(dir) {
		t.Fatal("a folder with no node runs")
	}
	if _, err := os.Stat(filepath.Join(dir, lockFile)); err == nil {
		t.Fatal("Running made a lock file")
	}
	if _, err := Init(dir, Setup{Name: "n"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local.json"), []byte(`{"addr":"127.0.0.1:1","token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if Running(dir) {
		t.Fatal("a stale local.json makes the node run")
	}

	n, err := Open(dir, Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	if !Running(dir) {
		t.Fatal("an open node does not run")
	}
	if _, err := Open(dir, Options{Local: true}); !errors.Is(err, ErrRunning) {
		t.Fatalf("a second Open: %v", err)
	}
	next, _ := p2p.NewSecret()
	if err := SetSecret(dir, next); !errors.Is(err, ErrRunning) {
		t.Fatalf("SetSecret under a running node: %v", err)
	}
	if err := Remove(dir); !errors.Is(err, ErrRunning) {
		t.Fatalf("Remove under a running node: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if Running(dir) {
		t.Fatal("a closed node runs")
	}
	if err := SetSecret(dir, next); err != nil {
		t.Fatal(err)
	}
	n, err = Open(dir, Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	n.Close()
}
