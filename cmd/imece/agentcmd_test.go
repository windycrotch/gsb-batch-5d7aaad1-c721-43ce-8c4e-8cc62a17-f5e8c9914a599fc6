package main

import (
	"imece/internal/mcp"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentWritesTheCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	node := filepath.Join(t.TempDir(), "node")

	code, out, msg := exec(t, "agent", "claude", "--dir", node)
	if code != 0 || !strings.Contains(out, "claude mcp add --scope user --transport http imece http://127.0.0.1:7810/mcp") || !strings.Contains(out, "claude mcp add --scope user imece --") || !strings.Contains(out, node) ||
		!strings.Contains(out, "/imece-todo, /imece-project and /imece-report.") || !strings.Contains(out, "start the agent in the imece app") {
		t.Fatalf("agent claude: %d %q %s", code, out, msg)
	}
	give, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "imece-todo", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"name: imece-todo", "description:", "$ARGUMENTS", "ASD-STE100", "imece_post", mcp.Texts{}.AgentMarkLine()} {
		if !strings.Contains(string(give), must) {
			t.Errorf("imece-todo.md lacks %q", must)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "imece-claim")); err == nil {
		t.Fatal("imece-claim was written: a machine takes work with the app's agent")
	}
	proj, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "imece-project", "SKILL.md"))
	if err != nil || !strings.Contains(string(proj), "imece_post_many") || !strings.Contains(string(proj), "waves") || !strings.Contains(string(proj), "$ARGUMENTS") {
		t.Fatalf("imece-project.md: %s %v", proj, err)
	}
	rep, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "imece-report", "SKILL.md"))
	if err != nil || !strings.Contains(string(rep), "I am not a developer") || !strings.Contains(string(rep), "$ARGUMENTS") {
		t.Fatalf("imece-report.md: %s %v", rep, err)
	}
	// imece-claim, imece-claim-loop and its brief gave way to the app's agent:
	// a run removes the files an earlier version wrote (a user's own file
	// stays: see below).
	commands := filepath.Join(home, ".claude", "commands")
	if err := os.MkdirAll(commands, 0o755); err != nil {
		t.Fatal(err)
	}
	oldClaim := filepath.Join(commands, "imece-claim.md")
	oldLoop := filepath.Join(commands, "imece-claim-loop.md")
	oldBrief := filepath.Join(node, retiredBrief)
	for _, p := range []string{oldClaim, oldLoop, oldBrief} {
		if err := os.WriteFile(p, []byte(mcp.AgentMark+" -->\nold\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, msg := exec(t, "agent", "claude", "--dir", node); code != 0 || !strings.Contains(out, "removed "+oldClaim) || !strings.Contains(out, "removed "+oldLoop) || !strings.Contains(out, "removed "+oldBrief) {
		t.Fatalf("a run after an old version: %d %q %s", code, out, msg)
	}
	for _, p := range []string{oldClaim, oldLoop, oldBrief} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s is still there", p)
		}
	}
	// The desktop app shows skills, not commands: a run moves the commands
	// an earlier version wrote into skills, and keeps a user's own command.
	oldTodo := filepath.Join(commands, "imece-todo.md")
	if err := os.WriteFile(oldTodo, []byte(mcp.AgentMark+" -->\nold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mineProj := filepath.Join(commands, "imece-project.md")
	if err := os.WriteFile(mineProj, []byte("my own"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, msg := exec(t, "agent", "claude", "--dir", node); code != 0 || !strings.Contains(out, "removed "+oldTodo) {
		t.Fatalf("a run after commands: %d %q %s", code, out, msg)
	}
	if _, err := os.Stat(oldTodo); err == nil {
		t.Error("the old imece-todo.md command is still there")
	}
	if _, err := os.Stat(mineProj); err != nil {
		t.Error("the user's own imece-project.md was removed")
	}
	// A second run replaces its own files.
	if code, _, msg := exec(t, "agent", "claude", "--dir", node); code != 0 {
		t.Fatalf("second run: %d %s", code, msg)
	}

	// Cursor appends the text after the command itself: no placeholder.
	if code, out, msg := exec(t, "agent", "cursor", "--dir", node); code != 0 || !strings.Contains(out, "mcp.json") {
		t.Fatalf("agent cursor: %d %q %s", code, out, msg)
	}
	cursor, _ := os.ReadFile(filepath.Join(home, ".cursor", "commands", "imece-todo.md"))
	if strings.Contains(string(cursor), "$ARGUMENTS") || !strings.Contains(string(cursor), "the text after this command") {
		t.Fatalf("cursor's imece-todo.md:\n%s", cursor)
	}
	if code, out, _ := exec(t, "agent", "codex", "--dir", node); code != 0 || !strings.Contains(out, "/prompts:imece-todo") {
		t.Fatalf("agent codex: %d %q", code, out)
	}

	// Files of the old names go if imece wrote them, and stay if they are the user's.
	cmds := filepath.Join(home, ".claude", "commands")
	put := func(name, text string) {
		if err := os.WriteFile(filepath.Join(cmds, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("imece-give.md", agentMark+"\nold")
	put("imece-work.md", "my own")
	if code, out, msg := exec(t, "agent", "claude", "--dir", node); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("rename: %d %q %s", code, out, msg)
	}
	if _, err := os.Stat(filepath.Join(cmds, "imece-give.md")); err == nil {
		t.Fatal("the old imece-give.md was kept")
	}
	if _, err := os.Stat(filepath.Join(cmds, "imece-work.md")); err != nil {
		t.Fatal("the user's imece-work.md was removed")
	}

	// A file of the user's own is not replaced.
	mine := filepath.Join(home, ".claude", "skills", "imece-todo", "SKILL.md")
	if err := os.WriteFile(mine, []byte("my own"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, msg := exec(t, "agent", "claude", "--dir", node); code == 0 || !strings.Contains(msg, "not written by imece") {
		t.Fatalf("a user's file: %d %s", code, msg)
	}
	if code, _, _ := exec(t, "agent", "vim"); code != 2 {
		t.Fatalf("an unknown client: %d", code)
	}
}

func TestPromptsCopiesAndAgentUsesThem(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("IMECE_PROMPTS", "")
	node := filepath.Join(t.TempDir(), "node")
	dir := filepath.Join(home, ".imece", "prompts")
	if code, out, msg := exec(t, "prompts"); code != 0 || !strings.Contains(out, dir) || !strings.Contains(out, "agent-task") || strings.Contains(out, "claim-loop") {
		t.Fatalf("prompts: %d %q %s", code, out, msg)
	}
	if code, _, _ := exec(t, "prompts", "nope"); code != 2 {
		t.Fatalf("an unknown text: %d", code)
	}
	if code, out, msg := exec(t, "prompts", "todo"); code != 0 || !strings.Contains(out, "wrote") {
		t.Fatalf("prompts todo: %d %q %s", code, out, msg)
	}
	if err := os.WriteFile(filepath.Join(dir, "todo.md"), []byte("MY TODO{{REQUEST}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := exec(t, "prompts", "todo"); code != 0 || !strings.Contains(out, "kept") {
		t.Fatalf("a second copy: %q", out)
	}
	if code, _, msg := exec(t, "agent", "claude", "--dir", node); code != 0 {
		t.Fatalf("agent: %s", msg)
	}
	todo, _ := os.ReadFile(filepath.Join(home, ".claude", "skills", "imece-todo", "SKILL.md"))
	own := mcp.Texts{Dir: dir}
	if !strings.Contains(string(todo), "MY TODO") || !strings.Contains(string(todo), own.AgentMarkLine()) || own.AgentMarkLine() == (mcp.Texts{}).AgentMarkLine() {
		t.Fatalf("imece-todo.md:\n%s", todo)
	}
}

// An update runs imece agent --refresh: it writes the commands again for the
// clients that have them from imece, and leaves the others alone.
func TestAgentRefreshWritesOnlyWhereImeceWrote(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	node := filepath.Join(t.TempDir(), "node")

	if code, out, msg := exec(t, "agent", "--refresh"); code != 0 || out != "" {
		t.Fatalf("refresh with no client set up: %d %q %s", code, out, msg)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); err == nil {
		t.Fatal("refresh made a directory for a client the user never set up")
	}
	if code, _, msg := exec(t, "agent", "claude", "--dir", node); code != 0 {
		t.Fatalf("agent claude: %d %s", code, msg)
	}
	todo := filepath.Join(home, ".claude", "skills", "imece-todo", "SKILL.md")
	if err := os.WriteFile(todo, []byte(mcp.AgentMark+" -->\nan old text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A file of the user's own with the name of a command stays.
	own := filepath.Join(home, ".codex", "prompts", "imece-todo.md")
	if err := os.MkdirAll(filepath.Dir(own), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, msg := exec(t, "agent", "--refresh")
	if code != 0 || !strings.Contains(out, "wrote "+todo) || strings.Contains(out, "codex") || strings.Contains(out, "cursor") || strings.Contains(out, "mcp add") {
		t.Fatalf("refresh: %d %q %s", code, out, msg)
	}
	if got, _ := os.ReadFile(todo); strings.Contains(string(got), "an old text") || !strings.Contains(string(got), "imece wait") {
		t.Fatalf("imece-todo.md was not written again: %s", got)
	}
	if got, _ := os.ReadFile(own); string(got) != "mine\n" {
		t.Fatalf("the user's own file changed: %q", got)
	}
	// A machine with only the commands of an earlier version gets the skills.
	home2 := t.TempDir()
	t.Setenv("HOME", home2)
	t.Setenv("USERPROFILE", home2)
	legacy := filepath.Join(home2, ".claude", "commands", "imece-todo.md")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(mcp.AgentMark+" -->\nold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(home2, ".claude", "skills", "imece-todo", "SKILL.md")
	if code, out, msg := exec(t, "agent", "--refresh"); code != 0 || !strings.Contains(out, "wrote "+skill) || !strings.Contains(out, "removed "+legacy) {
		t.Fatalf("refresh of old commands: %d %q %s", code, out, msg)
	}
	if code, _, _ := exec(t, "agent", "--refresh", "claude"); code != 2 {
		t.Fatalf("--refresh with a client: %d", code)
	}
}
