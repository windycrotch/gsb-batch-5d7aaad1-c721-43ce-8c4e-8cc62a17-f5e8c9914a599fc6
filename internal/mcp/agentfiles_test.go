package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOldAgentFilesAreNamed(t *testing.T) {
	dir := t.TempDir()
	put := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := put("old.md", AgentMark+" -->\n\nold text")
	cur := put("cur.md", Texts{}.AgentMarkLine()+"\n\ntext")
	own := put("own.md", "the user's own command")
	s := &Server{}
	s.SetAgentFiles(map[string]string{old: "imece agent claude", cur: "imece agent claude", own: "imece agent claude",
		filepath.Join(dir, "missing.md"): "imece agent codex"})
	got := s.staleText()
	if !strings.Contains(got, old) || strings.Contains(got, cur) || strings.Contains(got, own) || !strings.Contains(got, "imece agent claude") || strings.Contains(got, "codex") {
		t.Fatalf("stale text: %q", got)
	}
	if !strings.HasSuffix(s.instructions(), got) {
		t.Fatalf("the instructions should end with the stale text: %q", s.instructions())
	}
	brief := put("brief.md", AgentMark+" -->\n\nold brief")
	s.agentFiles[brief] = "imece agent <client>"
	if got := s.staleText(); strings.Contains(got, "<client>") {
		t.Fatalf("a fix for a named client also writes the brief: %q", got)
	}
	delete(s.agentFiles, old)
	if got := s.staleText(); !strings.Contains(got, "imece agent <client>") {
		t.Fatalf("with only the brief old: %q", got)
	}
	s.agentFiles[old] = "imece agent claude"
	if err := os.WriteFile(brief, []byte(Texts{}.AgentMarkLine()+"\n\nnew"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte(Texts{}.AgentMarkLine()+"\n\nnew"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.staleText(); got != "" || s.instructions() != s.texts.text("instructions") {
		t.Fatalf("no file is old now: %q", got)
	}
}
