package agentrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"imece/internal/proto"
)

// codexAgent is the Codex CLI, headless (codex exec).
type codexAgent struct{}

func (codexAgent) ID() string   { return "codex" }
func (codexAgent) Name() string { return "Codex" }

func (codexAgent) Find(given string, env []string) (string, error) {
	usual := append(usualCommands("codex"), "/opt/homebrew/bin/codex", "/usr/local/bin/codex")
	return findCommand("Codex", "codex", given, env, usual)
}

// Command starts the Codex CLI in Run.Home, the same folder for every task,
// as for Claude Code (Codex also writes its directory into its prompt); the
// work directory comes with --add-dir, and the prompt sends the agent
// there. The prompt comes on the input ("-").
//
//   - --dangerously-bypass-approvals-and-sandbox runs every command with no
//     question and no sandbox: a task needs the network (go, npm, git) and
//     writes outside its work directory (the Go build cache, for example).
//   - --ignore-user-config keeps ~/.codex/config.toml out: its MCP servers,
//     hooks, model and profile settings; the login still works. Hooks in
//     ~/.codex/hooks.json are then not trusted, so they do not run.
//     --ignore-rules keeps the user's execpolicy rules out.
//   - ~/.codex/AGENTS.md and the user's skills still load: the CLI has no
//     switch for them.
//   - --skip-git-repo-check: Run.Home is not a git repository.
//   - --ephemeral keeps the runs out of the user's Codex sessions; the CLI
//     has no session names, so Run.Name is not used.
func (codexAgent) Command(ctx context.Context, bin string, run Run) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, "exec", "--json",
		"--dangerously-bypass-approvals-and-sandbox",
		"--ignore-user-config", "--ignore-rules",
		"--skip-git-repo-check", "--ephemeral",
		"--color", "never",
		"--add-dir", run.WorkDir,
		"-")
	cmd.Dir = run.Home
	cmd.Stdin = strings.NewReader(run.Prompt)
	return cmd
}

func (codexAgent) Parser(out Output) Parser {
	return &codexParser{out: out, now: time.Now, start: time.Now()}
}

// ---------- the Codex CLI's JSONL ----------

// codexEvent is one line of `codex exec --json`.
type codexEvent struct {
	Type     string    `json:"type"`
	ThreadID string    `json:"thread_id"`
	Item     codexItem `json:"item"`
	Message  string    `json:"message"` // of an error
	Error    struct {
		Message string `json:"message"`
	} `json:"error"` // of turn.failed
	Usage struct {
		Input  int64 `json:"input_tokens"` // the cached tokens are in it
		Cached int64 `json:"cached_input_tokens"`
		Output int64 `json:"output_tokens"` // the reasoning tokens are in it
	} `json:"usage"`
}

// codexItem is a thread item: agent_message, reasoning, command_execution,
// file_change, mcp_tool_call, web_search, todo_list or error.
type codexItem struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Message  string `json:"message"`
	Command  string `json:"command"`
	Output   string `json:"aggregated_output"`
	ExitCode *int   `json:"exit_code"`
	Status   string `json:"status"`
	Changes  []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
	Query     string          `json:"query"`
	Items     []struct {
		Text      string `json:"text"`
		Completed bool   `json:"completed"`
	} `json:"items"`
}

type codexParser struct {
	out     Output
	now     func() time.Time
	start   time.Time
	failure string
	effort  proto.Effort
	in      int64
	cached  int64
	outTok  int64
}

func (p *codexParser) End() (proto.Effort, string) { return p.effort, p.failure }

func (p *codexParser) Line(raw []byte) {
	var ev codexEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			p.out.Log("output", clip(s, 600))
		}
		return
	}
	switch ev.Type {
	case "thread.started":
		p.out.Log("info", fmt.Sprintf("Codex session %s.", ev.ThreadID))
	case "item.started":
		p.started(ev.Item)
	case "item.completed":
		p.completed(ev.Item)
	case "turn.completed":
		// The CLI gives no time of its own: the runner's clock measures it.
		p.in += ev.Usage.Input
		p.cached += ev.Usage.Cached
		p.outTok += ev.Usage.Output
		d := p.now().Sub(p.start)
		p.effort = proto.Effort{Seconds: int64((d + time.Second - 1) / time.Second), Tokens: p.in + p.outTok}
		p.out.Log("result", fmt.Sprintf("The agent ended after %s: %s tokens in (%s from the cache), %s out.",
			d.Round(time.Second), count(p.in), count(p.cached), count(p.outTok)))
	case "turn.failed":
		p.failure = clip(strings.TrimSpace(ev.Error.Message), 600)
		p.out.Log("error", "Codex reports an error: "+p.failure)
	case "error":
		p.out.Log("error", clip(strings.TrimSpace(ev.Message), 800))
	}
}

// started logs a tool call when it starts: a command, a change of files, an
// MCP call or a web search. Messages and plans come when they are complete.
func (p *codexParser) started(it codexItem) {
	var line string
	switch it.Type {
	case "command_execution":
		line = "Shell  command: " + it.Command
	case "file_change":
		line = "Edit  " + codexChanges(it)
	case "mcp_tool_call":
		line = toolLine(it.Server+"."+it.Tool, it.Arguments)
	case "web_search":
		line = "WebSearch  query: " + it.Query
	default:
		return
	}
	p.out.ToolCall()
	p.out.Log("tool", clip(line, 600))
}

func (p *codexParser) completed(it codexItem) {
	switch it.Type {
	case "agent_message":
		if s := strings.TrimSpace(it.Text); s != "" {
			p.out.Log("agent", clip(s, 4000))
		}
	case "command_execution":
		s := strings.TrimSpace(it.Output)
		if it.ExitCode != nil && *it.ExitCode != 0 {
			p.out.Log("error", clip(fmt.Sprintf("exit status %d: %s", *it.ExitCode, s), 800))
		} else if s != "" {
			p.out.Log("output", clip(s, 800))
		}
	case "file_change":
		if it.Status == "failed" {
			p.out.Log("error", "The change failed: "+codexChanges(it))
		}
	case "mcp_tool_call":
		if e := strings.TrimSpace(string(it.Error)); e != "" && e != "null" {
			p.out.Log("error", compact(it.Error))
		} else if r := strings.TrimSpace(string(it.Result)); r != "" && r != "null" {
			p.out.Log("output", compact(it.Result))
		}
	case "todo_list":
		var lines []string
		for _, t := range it.Items {
			mark := "[ ]"
			if t.Completed {
				mark = "[x]"
			}
			lines = append(lines, mark+" "+t.Text)
		}
		if len(lines) > 0 {
			p.out.Log("agent", clip("Plan:\n"+strings.Join(lines, "\n"), 2000))
		}
	case "error":
		p.out.Log("error", clip(strings.TrimSpace(it.Message), 800))
	}
}

// codexChanges is the files of a file_change: "path (kind)", one after
// another.
func codexChanges(it codexItem) string {
	var parts []string
	for _, c := range it.Changes {
		parts = append(parts, c.Path+" ("+c.Kind+")")
	}
	return strings.Join(parts, ", ")
}
