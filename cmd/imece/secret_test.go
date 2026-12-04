package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/localapi"
	"imece/internal/node"
)

// secret --new looks at the node's lock, not at local.json: a node that was
// killed leaves its local.json, and its secret can still change.
func TestSecretNewUnderAStaleLocalJSONAndARunningNode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "n")
	if code, _, msg := exec(t, "init", "--dir", dir, "--name", "solo"); code != 0 {
		t.Fatalf("init: %d %s", code, msg)
	}
	stale := `{"addr":"127.0.0.1:1","token":"t"}`
	if err := os.WriteFile(filepath.Join(dir, localapi.FileName), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, msg := exec(t, "secret", "--dir", dir, "--new"); code != 0 || !strings.Contains(out, "New secret") {
		t.Fatalf("secret --new over a stale local.json: %d %s %s", code, out, msg)
	}

	unlock, err := node.Lock(dir) // what a running `imece node` holds
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if code, _, msg := exec(t, "secret", "--dir", dir, "--new"); code == 0 || !strings.Contains(msg, "stop the node") {
		t.Fatalf("secret --new under a running node: %d %s", code, msg)
	}
}
