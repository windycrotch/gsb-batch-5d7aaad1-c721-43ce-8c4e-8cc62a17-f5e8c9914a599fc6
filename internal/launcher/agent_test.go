package launcher

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func agentOf(st map[string]any) map[string]any {
	a, _ := st["agent"].(map[string]any)
	return a
}

// The page starts the agent for the node when it runs, shows its state and
// log, and stops it; stopping the node stops the agent too.
func TestThePageRunsTheAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	f := newFixture(t, nil)
	if agentOf(f.ok("GET", "/state", nil)) != nil {
		t.Fatal("an agent shows with no network")
	}
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/stop", nil)
	a := agentOf(f.ok("GET", "/state", nil))
	if a == nil || a["phase"] != "stopped" || a["for"] != "node" || a["node_up"] != false {
		t.Fatalf("the agent: %v", a)
	}
	claude := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"tags": " go , docs ", "command": claude}
	if code, msg := f.status("POST", "/agent/start", body); code != http.StatusConflict || !strings.Contains(msg, "start the node first") {
		t.Fatalf("an agent with the node stopped: %d %s", code, msg)
	}
	if log := f.ok("GET", "/agent/log?after=0", nil)["entries"].([]any); len(log) != 1 || !strings.Contains(log[0].(map[string]any)["text"].(string), "the node does not run") {
		t.Fatalf("the refused start is not in the log: %v", log)
	}
	f.ok("POST", "/start", nil)
	a = agentOf(f.ok("POST", "/agent/start", body))
	if a["phase"] != "waiting" || a["agent"] != "Claude Code" || a["command"] != claude || a["dir"] != f.dir || len(a["tags"].([]any)) != 2 {
		t.Fatalf("the agent after start: %v", a)
	}
	if code, msg := f.status("POST", "/agent/start", map[string]any{"agent": "nope"}); code != http.StatusConflict || !strings.Contains(msg, "already running") && !strings.Contains(msg, "no agent") {
		t.Fatalf("an unknown agent: %d %s", code, msg)
	}
	if code, msg := f.status("POST", "/agent/start", body); code != http.StatusConflict || !strings.Contains(msg, "already running") {
		t.Fatalf("a second start: %d %s", code, msg)
	}
	if code, _ := f.status("POST", "/dir", map[string]any{"dir": t.TempDir()}); code != http.StatusConflict {
		t.Fatalf("another folder while the agent runs: %d", code)
	}
	var text string
	waitFor(t, func() bool {
		log := f.ok("GET", "/agent/log?after=0", nil)
		text = ""
		for _, e := range log["entries"].([]any) {
			text += e.(map[string]any)["text"].(string) + "\n"
		}
		return strings.Contains(text, "The agent started") && strings.Contains(text, "tags: go, docs")
	})
	if last := f.ok("GET", "/agent/log?after=0&limit=1", nil)["entries"].([]any); len(last) != 1 {
		t.Fatalf("limit 1: %v", last)
	}
	if later := f.ok("GET", "/agent/log?after=1000000", nil)["entries"].([]any); len(later) != 0 {
		t.Fatalf("entries after the last: %v", later)
	}
	// The settings come back on the page next time.
	if a := agentOf(f.ok("GET", "/state", nil)); a["tags_setting"] != "go , docs" || a["command_setting"] != claude || a["agent_setting"] != "claude" || len(a["agents"].([]any)) != 3 {
		t.Fatalf("the settings: %v", a)
	}
	f.ok("POST", "/stop", nil)
	if a := agentOf(f.ok("GET", "/state", nil)); a["phase"] != "stopped" {
		t.Fatalf("the agent after the node stopped: %v", a)
	}
}

// With a worker, the agent does the worker's tasks: a node never takes the
// tasks it gives out.
func TestTheAgentWorksForTheWorker(t *testing.T) {
	f := newFixture(t, nil)
	f.ok("POST", "/init", map[string]any{"name": "box"})
	f.ok("POST", "/worker", map[string]any{})
	if a := agentOf(f.ok("GET", "/state", nil)); a["for"] != "worker" || a["dir"] != WorkerDir(f.dir) || a["node_up"] != true {
		t.Fatalf("the agent: %v", a)
	}
}
