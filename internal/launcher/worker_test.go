package launcher

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
)

func workerOf(t *testing.T, st map[string]any) map[string]any {
	t.Helper()
	w, _ := st["worker"].(map[string]any)
	return w
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAWorkerNeedsANetwork(t *testing.T) {
	f := newFixture(t, nil)
	if code, _ := f.status("POST", "/worker", map[string]any{}); code != http.StatusConflict {
		t.Fatalf("a worker without a network: %d", code)
	}
	if workerOf(t, f.ok("GET", "/state", nil)) != nil {
		t.Fatal("a worker shows with no network")
	}
}

func TestJoinOnAMachineWithANodeAddsAWorker(t *testing.T) {
	f := newFixture(t, nil)
	net := f.ok("POST", "/init", map[string]any{"name": "box"})["network"]
	f.ok("POST", "/worker", map[string]any{}) // no name: box-worker
	w := workerOf(t, f.ok("GET", "/state", nil))
	if w == nil || w["running"] != true || w["network"] != net || w["dir"] != WorkerDir(f.dir) {
		t.Fatalf("the worker: %v", w)
	}
	if _, err := os.Stat(filepath.Join(WorkerDir(f.dir), localapi.FileName)); err != nil {
		t.Fatal("the worker did not run in its own folder")
	}
	if code, _ := f.status("POST", "/worker", map[string]any{}); code != http.StatusConflict {
		t.Fatalf("a second worker: %d", code)
	}
	// It is a node of its own: another key, the same network.
	a, _ := node.ReadSecret(f.dir)
	b, _ := node.ReadSecret(WorkerDir(f.dir))
	if a.String() != b.String() {
		t.Fatal("the worker has another secret")
	}
	ka, _ := os.ReadFile(filepath.Join(f.dir, "node.key"))
	kb, _ := os.ReadFile(filepath.Join(WorkerDir(f.dir), "node.key"))
	if len(ka) == 0 || string(ka) == string(kb) {
		t.Fatal("the worker shares the node's key")
	}
}

func TestTheWorkerFollowsTheSecretAndTheNode(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/worker", map[string]any{"name": "helper"})
	if code, _ := f.status("POST", "/secret/new", nil); code != http.StatusConflict {
		t.Fatalf("a new secret under a running worker: %d", code)
	}
	if code, _ := f.status("POST", "/delete", map[string]any{"network": f.ok("GET", "/state", nil)["network"]}); code != http.StatusConflict {
		t.Fatalf("delete under a running worker: %d", code)
	}
	f.ok("POST", "/worker/stop", nil)
	net := f.ok("POST", "/secret/new", nil)["network"]
	if w := workerOf(t, f.ok("GET", "/state", nil)); w["network"] != net {
		t.Fatalf("the worker stayed in the old network: %v", w["network"])
	}
	f.ok("POST", "/worker/start", nil)
	f.ok("POST", "/worker/stop", nil)
	f.ok("POST", "/delete", map[string]any{"network": net})
	if workerOf(t, f.ok("GET", "/state", nil)) != nil {
		t.Fatal("the worker outlived its node")
	}
}

func TestAutostartRunsTheWorker(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/worker", map[string]any{})
	f.ok("POST", "/worker/stop", nil)
	f.s.Autostart()
	waitFor(t, func() bool {
		w := workerOf(t, f.ok("GET", "/state", nil))
		return w["running"] == true && f.ok("GET", "/state", nil)["running"] == true
	})
}

func TestDeleteTheWorker(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/worker", map[string]any{})
	if code, _ := f.status("POST", "/worker/delete", nil); code != http.StatusConflict {
		t.Fatalf("delete a running worker: %d", code)
	}
	f.ok("POST", "/worker/stop", nil)
	f.ok("POST", "/worker/delete", nil)
	if workerOf(t, f.ok("GET", "/state", nil)) != nil {
		t.Fatal("the worker is still there")
	}
	if _, err := node.ReadSecret(f.dir); err != nil {
		t.Fatal("deleting the worker took the node")
	}
}
