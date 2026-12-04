package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"imece/internal/identity"
	"imece/internal/localapi"
	"imece/internal/testnet"
)

// TestMain points the texts folder at an empty one, so the user's own texts
// in ~/.imece/prompts do not change what the tests see.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "imece-prompts")
	if err != nil {
		panic(err)
	}
	os.Setenv("IMECE_PROMPTS", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func exec(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), env{strings.NewReader(""), &out, &errb}, args)
	return code, out.String(), errb.String()
}

func TestArgumentHandling(t *testing.T) {
	if code, _, _ := exec(t); code != 2 {
		t.Fatalf("no command: %d", code)
	}
	if code, _, msg := exec(t, "frobnicate"); code != 2 || !strings.Contains(msg, "unknown command") {
		t.Fatalf("unknown command: %d %q", code, msg)
	}
	if code, out, _ := exec(t, "help"); code != 0 || out != "" {
		t.Fatalf("help: %d", code)
	}
	dir := t.TempDir()
	if code, _, msg := exec(t, "accept", "--dir", dir); code != 2 || !strings.Contains(msg, "usage: imece accept") {
		t.Fatalf("missing id: %d %q", code, msg)
	}
	if code, _, msg := exec(t, "join", "--dir", dir, "imece-secret-v2:abc"); code != 2 || !strings.Contains(msg, "never from the command line") {
		t.Fatalf("join with the secret as an argument: %d %q", code, msg)
	}
	if code, _, msg := exec(t, "status", "--dir", dir); code != 1 || !strings.Contains(msg, "not running") {
		t.Fatalf("no daemon: %d %q", code, msg)
	}
	t.Setenv("IMECE_DIR", dir)
	if code, _, msg := exec(t, "status"); code != 1 || !strings.Contains(msg, "not running") {
		t.Fatalf("IMECE_DIR: %d %q", code, msg)
	}
}

func TestPositionalsAndFlagsInAnyOrder(t *testing.T) {
	c := newCLI("x", env{stderr: &bytes.Buffer{}}, true)
	reason := c.String("reason", "", "")
	if err := c.parse([]string{"id1", "--reason", "bad", "--json"}); err != nil {
		t.Fatal(err)
	}
	if *reason != "bad" || !c.json || len(c.args) != 1 || c.args[0] != "id1" {
		t.Fatalf("%q %v %v", *reason, c.json, c.args)
	}
}

// A node key can start with "-": it is a positional argument, not an
// unknown flag. "--" ends the flags; a flag's value may start with "-"; an
// unknown flag is still an error.
func TestAKeyThatStartsWithADash(t *testing.T) {
	raw := make([]byte, 32)
	raw[0] = 0xF8 // base64url: the first six bits, 62, are "-"
	key := string(identity.FromEd(raw))
	if key[0] != '-' {
		t.Fatalf("the key %q does not start with -", key)
	}
	c := newCLI("x", env{stderr: &bytes.Buffer{}}, true)
	reason := c.String("reason", "", "")
	if err := c.parse([]string{key, "task1", "--reason", "-not-a-flag", "--json"}); err != nil {
		t.Fatal(err)
	}
	if *reason != "-not-a-flag" || !c.json || len(c.args) != 2 || c.args[0] != key || c.args[1] != "task1" {
		t.Fatalf("%q %v %q", *reason, c.json, c.args)
	}
	c = newCLI("x", env{stderr: &bytes.Buffer{}}, true)
	if err := c.parse([]string{"--json", "--", "-x", "--json"}); err != nil || !c.json || len(c.args) != 2 || c.args[0] != "-x" || c.args[1] != "--json" {
		t.Fatalf("after --: %v %v %q", err, c.json, c.args)
	}
	c = newCLI("x", env{stderr: &bytes.Buffer{}}, true)
	if err := c.parse([]string{"--nope"}); err == nil || !strings.Contains(err.Error(), "not defined") {
		t.Fatalf("an unknown flag: %v", err)
	}
	c = newCLI("x", env{stderr: &bytes.Buffer{}}, true)
	if err := c.parse([]string{"--dir=/a", "id", "--json=false"}); err != nil || c.dir != "/a" || c.json || len(c.args) != 1 {
		t.Fatalf("flags with =: %v %q %v %q", err, c.dir, c.json, c.args)
	}
}

func TestCommandsAgainstARunningNode(t *testing.T) {
	nw := testnet.New(t)
	w := nw.Join("worker", nw.Founder)
	od, wd := "--dir="+nw.Founder.Dir, "--dir="+w.Dir

	code, out, msg := exec(t, "post", "write it", od, "--body", "the body", "--tags", "a,b", "--json")
	if code != 0 {
		t.Fatalf("post: %d %s", code, msg)
	}
	var task struct{ ID string }
	if err := json.Unmarshal([]byte(out), &task); err != nil || task.ID == "" {
		t.Fatalf("post --json: %q %v", out, err)
	}
	if _, out, _ := exec(t, "tasks", od); !strings.Contains(out, "write it") || !strings.Contains(out, "open") {
		t.Fatalf("tasks: %q", out)
	}
	if code, out, _ := exec(t, "tasks", task.ID, od); code != 0 || !strings.Contains(out, "the body") {
		t.Fatalf("task: %q", out)
	}
	if _, out, _ := exec(t, "status", od); !strings.Contains(out, "founder") {
		t.Fatalf("status: %q", out)
	}
	if _, out, _ := exec(t, "peers", wd); !strings.Contains(out, "founder") {
		t.Fatalf("peers: %q", out)
	}
	if code, _, msg := exec(t, "reject", task.ID, od); code != 2 || !strings.Contains(msg, "--reason") {
		t.Fatalf("reject without reason: %d %q", code, msg)
	}
	if code, _, msg := exec(t, "accept", task.ID, od); code != 1 || !strings.Contains(msg, "not in a state") {
		t.Fatalf("accept an open task: %d %q", code, msg)
	}
	if code, _, _ := exec(t, "cancel", task.ID, od); code != 0 {
		t.Fatal("cancel")
	}
	if code, _, _ := exec(t, "reopen", task.ID, od, "--body", "new text"); code != 0 {
		t.Fatal("reopen")
	}
	if _, out, _ := exec(t, "tasks", task.ID, od); !strings.Contains(out, "new text") {
		t.Fatalf("reopened: %q", out)
	}
	for _, c := range []string{"jobs", "receipts", "stale"} {
		if code, _, msg := exec(t, c, od); code != 0 {
			t.Fatalf("%s: %d %s", c, code, msg)
		}
	}
}

func TestInitAndDaemon(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "n")
	t.Setenv("IMECE_OFFLINE", "1") // the daemon below must not reach the internet
	code, out, msg := exec(t, "init", "--dir", dir, "--name", "solo")
	if code != 0 || !strings.Contains(out, "imece-secret-v2:") {
		t.Fatalf("init: %d %s %s", code, out, msg)
	}
	if code, _, _ := exec(t, "init", "--dir", dir); code == 0 {
		t.Fatal("init over an existing node must fail")
	}
	if code, shown, _ := exec(t, "secret", "--dir", dir); code != 0 || !strings.Contains(out, strings.TrimSpace(shown)) {
		t.Fatalf("secret shows another secret than init printed: %q", shown)
	}
	other := filepath.Join(t.TempDir(), "other")
	secretFile := filepath.Join(t.TempDir(), "s")
	if code, shown, _ := exec(t, "secret", "--dir", dir); code != 0 || os.WriteFile(secretFile, []byte(shown), 0o600) != nil {
		t.Fatal("secret")
	}
	if code, out, msg := exec(t, "join", "--dir", other, "--name", "second", "--secret-file", secretFile); code != 0 || !strings.Contains(out, "Joined network") {
		t.Fatalf("join: %d %s %s", code, out, msg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, env{strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}}, []string{"node", "--dir", dir, "--local-port", "0"})
	}()
	path := filepath.Join(dir, localapi.FileName)
	var api *localapi.Client
	for i := 0; i < 100 && api == nil; i++ {
		if c, err := localapi.NewClient(path); err == nil {
			api = c
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if api == nil {
		t.Fatal("the daemon never wrote local.json")
	}
	st, err := api.Status(context.Background())
	if err != nil || st.Name != "solo" || st.Network == "" {
		t.Fatalf("status: %+v %v", st, err)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("daemon exit %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("local.json left behind: %v", err)
	}
}
