package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"imece/internal/launcher"
	"imece/internal/mcp"
)

// agentClient is where an MCP client keeps the user's own commands, and how
// the text after a command reaches the command's file.
type agentClient struct {
	dir     string // under the home directory
	skill   bool   // a command is a skill: dir/<name>/SKILL.md, not dir/<name>.md
	legacy  string // a directory under home where earlier versions wrote the commands; "" if none
	arg     string // placeholder for the text after the command; "" if the client appends it
	front   bool   // the file starts with a description block
	call    string // how the user runs a command, with %s for its name
	connect string // how the MCP server is added, with %[1]s the binary, %[2]s the node directory, %[3]s the MCP address and %[4]s its token
}

var agentClients = map[string]agentClient{
	// Claude Code keeps the commands as skills: the desktop app's "/" menu
	// shows ~/.claude/skills and not ~/.claude/commands.
	"claude": {dir: ".claude/skills", skill: true, legacy: ".claude/commands", arg: "$ARGUMENTS", front: true, call: "/%s",
		connect: "Add the MCP server (once), to the running imece app:\n  claude mcp add --scope user --transport http imece %[3]s --header \"Authorization: Bearer %[4]s\"\nOr, with no app, as a program of the agent:\n  claude mcp add --scope user imece -- %[1]q mcp --dir %[2]q\n"},
	"cursor": {dir: ".cursor/commands", call: "/%s",
		connect: "Add the MCP server (once) to ~/.cursor/mcp.json, for the running imece app:\n  { \"mcpServers\": { \"imece\": { \"url\": \"%[3]s\", \"headers\": { \"Authorization\": \"Bearer %[4]s\" } } } }\nOr, with no app, as a program of the agent:\n  { \"mcpServers\": { \"imece\": { \"command\": %[1]q, \"args\": [\"mcp\", \"--dir\", %[2]q] } } }\n"},
	"codex": {dir: ".codex/prompts", arg: "$ARGUMENTS", front: true, call: "/prompts:%s",
		connect: "Add the MCP server (once) to ~/.codex/config.toml, for the running imece app:\n  [mcp_servers.imece]\n  url = \"%[3]s\"\n  http_headers = { \"Authorization\" = \"Bearer %[4]s\" }\n  tool_timeout_sec = 120\nOr, with no app, as a program of the agent:\n  [mcp_servers.imece]\n  command = %[1]q\n  args = [\"mcp\", \"--dir\", %[2]q]\n  tool_timeout_sec = 120\n"},
}

// agentCommands are the commands written for every client.
var agentCommands = []struct{ name, prompt, desc, hint string }{
	{"imece-todo", "todo", "Give work to the imece network: cut it into task cards, post them, check what comes back.", "<the work, in your words>"},
	{"imece-project", "project", "Run a whole project on the imece network: plan it in waves of task cards, give each wave out, merge the results.", "<the project, in your words>"},
	{"imece-report", "report", "Report a problem or a request to the imece network: a developer's agent does it, checks it and sends back the evidence.", "<the problem or the request, in your words>"},
}

// retiredCommands are names earlier versions wrote; imece agent removes them
// when it wrote them. imece-claim-loop and imece-claim gave way to the agent
// of the imece app: a machine takes work with it, not through MCP.
var retiredCommands = []string{"imece-give", "imece-work", "imece-claim-loop", "imece-claim"}

// retiredBrief is the file in the node directory where earlier versions kept
// the brief of a claim-loop subagent; imece agent removes it.
const retiredBrief = "claim-loop-brief.md"

// writeOwn writes a file imece wrote before, or a new one; it refuses to
// replace a file of the user's own.
func writeOwn(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && !bytes.Contains(old, []byte(agentMark)) {
		return fmt.Errorf("%s exists and was not written by imece; move it away and run this again", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// removeOwn removes a file that imece wrote, and tells whether it did.
func removeOwn(path string) bool {
	old, err := os.ReadFile(path)
	return err == nil && bytes.Contains(old, []byte(agentMark)) && os.Remove(path) == nil
}

// agentMark starts the first line of a file imece wrote; only such files
// are replaced.
const agentMark = mcp.AgentMark

// path is the file of the command name for this client.
func (ac agentClient) path(home, name string) string {
	if ac.skill {
		return filepath.Join(home, filepath.FromSlash(ac.dir), name, "SKILL.md")
	}
	return filepath.Join(home, filepath.FromSlash(ac.dir), name+".md")
}

// legacyPath is the file where an earlier version wrote the command name for
// this client; "" if it wrote them where they are now.
func (ac agentClient) legacyPath(home, name string) string {
	if ac.legacy == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(ac.legacy), name+".md")
}

// agentFiles are the files imece agent writes for each client, each with the
// command that writes it again; the MCP server says when one is out of date.
// A file in a client's legacy place is out of date too, until a run moves it.
func agentFiles(home, bin, dir string) map[string]string {
	files := map[string]string{}
	for name, ac := range agentClients {
		fix := fmt.Sprintf("%q agent %s --dir %q", bin, name, dir)
		for _, cmd := range agentCommands {
			files[ac.path(home, cmd.name)] = fix
			if old := ac.legacyPath(home, cmd.name); old != "" {
				files[old] = fix
			}
		}
	}
	return files
}

func cmdAgent(_ context.Context, e env, args []string) error {
	c := newCLI("agent", e, false)
	var refresh bool
	c.BoolVar(&refresh, "refresh", false, "write again the commands of every client that has them from imece; for update scripts")
	if err := c.parse(args); err != nil {
		return err
	}
	if refresh {
		if err := c.positional(0, 0); err != nil {
			return err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		return refreshAgents(e, home)
	}
	if err := c.positional(1, 1); err != nil {
		return err
	}
	ac, ok := agentClients[c.args[0]]
	if !ok {
		return usagef("unknown client %q: use claude, cursor or codex", c.args[0])
	}
	dir, err := c.nodeDir()
	if err != nil {
		return err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	texts := mcp.Texts{Dir: textsDir()}
	if removeOwn(filepath.Join(dir, retiredBrief)) {
		fmt.Fprintf(e.stdout, "removed %s (the imece app runs the agent now)\n", filepath.Join(dir, retiredBrief))
	}
	if err := writeAgentCommands(e, ac, home, texts); err != nil {
		return err
	}
	token, err := launcher.MCPToken(dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "\n"+ac.connect, bin, dir, launcher.MCPURL(dir), token)
	fmt.Fprintf(e.stdout, "The token (in %s, for you only) opens the MCP address and nothing else.\n", filepath.Join(dir, launcher.MCPTokenFile))
	var calls []string
	for _, cmd := range agentCommands {
		calls = append(calls, fmt.Sprintf(ac.call, cmd.name))
	}
	list := calls[0]
	if n := len(calls); n > 1 {
		list = strings.Join(calls[:n-1], ", ") + " and " + calls[n-1]
	}
	fmt.Fprintf(e.stdout, "\nThen, in the agent: %s.\nTo take work on this machine, start the agent in the imece app (imece app); it needs no MCP.\n", list)
	return nil
}

// writeAgentCommands writes the commands of one client and removes the
// retired ones that imece wrote.
func writeAgentCommands(e env, ac agentClient, home string, texts mcp.Texts) error {
	for _, cmd := range agentCommands {
		text, _ := texts.CommandText(cmd.prompt, ac.arg)
		var b bytes.Buffer
		if ac.front {
			b.WriteString("---\n")
			if ac.skill {
				fmt.Fprintf(&b, "name: %s\n", cmd.name)
			}
			fmt.Fprintf(&b, "description: %q\nargument-hint: %q\n---\n", cmd.desc, cmd.hint)
		}
		b.WriteString(texts.AgentMarkLine() + "\n\n" + text + "\n")
		path := ac.path(home, cmd.name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := writeOwn(path, b.Bytes()); err != nil {
			return err
		}
		fmt.Fprintf(e.stdout, "wrote %s\n", path)
		if old := ac.legacyPath(home, cmd.name); old != "" && removeOwn(old) {
			fmt.Fprintf(e.stdout, "removed %s (moved to %s)\n", old, path)
		}
	}
	old := ac.dir
	if ac.legacy != "" {
		old = ac.legacy
	}
	for _, name := range retiredCommands {
		if path := filepath.Join(home, filepath.FromSlash(old), name+".md"); removeOwn(path) {
			fmt.Fprintf(e.stdout, "removed %s (retired)\n", path)
		}
	}
	return nil
}

// refreshAgents writes the commands again for each client that has one from
// imece already, so an update brings the new texts. A client the user never
// set up is left alone, and so is a file of the user's own.
func refreshAgents(e env, home string) error {
	names := make([]string, 0, len(agentClients))
	for name := range agentClients {
		names = append(names, name)
	}
	sort.Strings(names)
	texts := mcp.Texts{Dir: textsDir()}
	for _, name := range names {
		ac := agentClients[name]
		ours := false
		for _, cmd := range agentCommands {
			for _, path := range []string{ac.path(home, cmd.name), ac.legacyPath(home, cmd.name)} {
				if path == "" {
					continue
				}
				old, err := os.ReadFile(path)
				ours = ours || (err == nil && bytes.Contains(old, []byte(agentMark)))
			}
		}
		if !ours {
			continue
		}
		if err := writeAgentCommands(e, ac, home, texts); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}
