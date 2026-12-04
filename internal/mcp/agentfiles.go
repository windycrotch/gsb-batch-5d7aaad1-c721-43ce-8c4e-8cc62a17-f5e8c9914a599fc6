package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sort"
	"strings"
)

// AgentMark starts the first line of a file that imece agent wrote (its
// commands); only such files are replaced. Older versions
// wrote it with " -->" right after it and no texts version.
const AgentMark = "<!-- written by `imece agent`; it rewrites this file"

// AgentMarkLine is the first line imece agent writes now: the mark and the
// version of the texts, so that a server can tell an old file.
func (t Texts) AgentMarkLine() string { return AgentMark + "; texts " + t.TextsVersion() + " -->" }

// TextsVersion is a short hash of every text that imece agent writes. Paths
// and options are left out (fixed values stand for them), so the version
// changes only when the texts change: a new imece, or a change to a file in
// Dir.
func (t Texts) TextsVersion() string {
	h := sha256.New()
	for _, name := range []string{"todo", "project", "report"} {
		for _, arg := range []string{"ARG", ""} { // clients with and without a placeholder
			text, _ := t.CommandText(name, arg)
			h.Write([]byte(text))
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// SetAgentFiles gives the files that imece agent may have written, each with
// the command that writes it again. A tool answer and the instructions then
// say when such a file is out of date: an old command can make an agent waste
// many tokens, and nothing else tells the user.
func (s *Server) SetAgentFiles(files map[string]string) { s.agentFiles = files }

// staleText names the files that imece agent wrote with other texts, and how
// to write them again; empty if there are none.
func (s *Server) staleText() string {
	if len(s.agentFiles) == 0 {
		return ""
	}
	line := []byte(s.texts.AgentMarkLine())
	var paths []string
	fixes := map[string]bool{}
	for path, fix := range s.agentFiles {
		b, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(b, []byte(AgentMark)) || bytes.Contains(b, line) {
			continue
		}
		paths = append(paths, path)
		fixes[fix] = true
	}
	if len(paths) == 0 {
		return ""
	}
	sort.Strings(paths)
	// A fix with <client> in it (the brief, which every client shares) is
	// left out when a fix for a named client writes the brief too.
	var cmds, generic []string
	for f := range fixes {
		if strings.Contains(f, "<client>") {
			generic = append(generic, f)
		} else {
			cmds = append(cmds, f)
		}
	}
	if len(cmds) == 0 {
		cmds = generic
	}
	sort.Strings(cmds)
	return "Out of date: the imece commands installed for an agent do not match the texts of this imece, from another version or from a change in the texts folder (" + strings.Join(paths, ", ") +
		"). Old commands can waste many tokens. Tell your user once, in one line, to run: " + strings.Join(cmds, " ; ")
}
