package agentrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"imece/internal/proto"
)

// claudeAgent is Claude Code, headless (claude -p).
type claudeAgent struct{}

func (claudeAgent) ID() string   { return "claude" }
func (claudeAgent) Name() string { return "Claude Code" }

// claudeTools are the built-in tools of Claude Code the agent gets: what a
// code or research task needs. Each tool's schema is sent on every turn:
// with this set and no MCP server, a turn reads about 10k tokens of fixed
// context, where the full set and the imece MCP server took about 25k.
const claudeTools = "Bash,Read,Edit,Write,Glob,Grep,WebFetch,WebSearch,TodoWrite"

// claudeSettings turns off a built-in plugin of Claude Code that does not
// load at the same moment in every run: when it is there in one run and not
// in the next, the system prompt differs and the prompt cache breaks early
// (measured: about 7k tokens written for each task instead of about 2k). The
// agent does not use it (it draws charts).
const claudeSettings = `{"enabledPlugins":{"cc-plugin-easel@builtin":false}}`

func (claudeAgent) Find(given string, env []string) (string, error) {
	var usual []string
	if home, err := os.UserHomeDir(); err == nil {
		usual = append(usual, filepath.Join(home, ".claude", "local", "claude"))
	}
	usual = append(usual, usualCommands("claude")...)
	usual = append(usual, wingetPackage("Anthropic.ClaudeCode", "claude.exe")...)
	usual = append(usual, "/opt/homebrew/bin/claude", "/usr/local/bin/claude")
	return findCommand("Claude Code", "claude", given, env, usual)
}

// Command starts Claude Code in Run.Home, the same folder for every task:
// Claude Code writes its current directory into its system prompt, so a new
// agent reads that prompt from the last one's prompt cache (measured: about
// 2k tokens written for a task instead of about 5k). The work directory
// comes with --add-dir, and the prompt sends the agent there.
//
//   - --setting-sources "" keeps the user's own settings out (hooks,
//     plugins, CLAUDE.md): a hook that rewrites commands or sets the reply
//     language must not change how a task is done. The login still works.
//   - --strict-mcp-config with no --mcp-config: no MCP server at all; the
//     agent ends a task with ResultFile.
//   - --name and --remote-control name the session imece-worker:<task>,
//     so the user can follow it in claude.ai.
func (claudeAgent) Command(ctx context.Context, bin string, run Run) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, "-p",
		"--output-format", "stream-json", "--verbose",
		"--dangerously-skip-permissions",
		"--setting-sources", "", "--settings", claudeSettings,
		"--tools", claudeTools,
		"--strict-mcp-config",
		"--add-dir", run.WorkDir,
		"--name", run.Name,
		"--remote-control", run.Name)
	cmd.Dir = run.Home
	cmd.Stdin = strings.NewReader(run.Prompt)
	return cmd
}

func (claudeAgent) Parser(out Output) Parser { return &claudeParser{out: out} }

// ---------- Claude Code's stream-json ----------

// event is one line of `claude -p --output-format stream-json --verbose`.
type event struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	Model     string `json:"model"`
	SessionID string `json:"session_id"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Result     string  `json:"result"`
	IsError    bool    `json:"is_error"`
	NumTurns   int     `json:"num_turns"`
	DurationMS int64   `json:"duration_ms"`
	CostUSD    float64 `json:"total_cost_usd"`
	Usage      struct {
		Input         int64 `json:"input_tokens"`
		Output        int64 `json:"output_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type block struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error"`
}

// parser turns the events into log entries.
type claudeParser struct {
	out     Output
	failure string       // the error of the result event, if any
	effort  proto.Effort // from the result event
}

func (p *claudeParser) End() (proto.Effort, string) { return p.effort, p.failure }

func (p *claudeParser) Line(raw []byte) {
	var ev event
	if err := json.Unmarshal(raw, &ev); err != nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			p.out.Log("output", clip(s, 600))
		}
		return
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" {
			p.out.Log("info", fmt.Sprintf("Claude Code session %s, model %s.", ev.SessionID, ev.Model))
		}
	case "assistant":
		for _, b := range blocks(ev.Message.Content) {
			switch b.Type {
			case "text":
				if s := strings.TrimSpace(b.Text); s != "" {
					p.out.Log("agent", clip(s, 4000))
				}
			case "tool_use":
				p.out.ToolCall()
				p.out.Log("tool", toolLine(b.Name, b.Input))
			}
		}
	case "user":
		for _, b := range blocks(ev.Message.Content) {
			if b.Type != "tool_result" {
				continue
			}
			kind := "output"
			if b.IsError {
				kind = "error"
			}
			if s := strings.TrimSpace(resultText(b.Content)); s != "" {
				p.out.Log(kind, clip(s, 800))
			}
		}
	case "result":
		in := ev.Usage.Input + ev.Usage.CacheRead + ev.Usage.CacheCreation
		p.effort = proto.Effort{Seconds: (ev.DurationMS + 999) / 1000, Tokens: in + ev.Usage.Output}
		p.out.Log("result", fmt.Sprintf("The agent ended after %s, %d turns: %s tokens in (%s from the cache), %s out, $%.2f.",
			(time.Duration(ev.DurationMS)*time.Millisecond).Round(time.Second), ev.NumTurns,
			count(in), count(ev.Usage.CacheRead), count(ev.Usage.Output), ev.CostUSD))
		if ev.IsError || (ev.Subtype != "" && ev.Subtype != "success") {
			p.failure = strings.TrimSpace(ev.Subtype + " " + clip(ev.Result, 600))
			p.out.Log("error", "Claude Code reports an error: "+p.failure)
		}
	}
}

// blocks reads message content: an array of blocks, or a plain string.
func blocks(raw json.RawMessage) []block {
	var bs []block
	if json.Unmarshal(raw, &bs) == nil {
		return bs
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return []block{{Type: "text", Text: s}}
	}
	return nil
}

// resultText is the text of a tool result: a string, or text blocks.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []string
	for _, b := range blocks(raw) {
		if b.Text != "" {
			parts = append(parts, b.Text)
		} else if b.Type != "" {
			parts = append(parts, "["+b.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// toolKeys are the inputs that say most about a call, in order of choice.
var toolKeys = []string{"command", "file_path", "path", "pattern", "url", "query", "description", "summary", "question", "reason", "message", "prompt"}

// toolLine is a call in one line: the tool and its telling inputs. The text
// of an output file stays out; its name is enough.
func toolLine(name string, input json.RawMessage) string {
	name = strings.TrimPrefix(name, "mcp__imece__")
	var in map[string]any
	if json.Unmarshal(input, &in) != nil || len(in) == 0 {
		return name
	}
	var parts []string
	for _, k := range toolKeys {
		if v, ok := in[k]; ok {
			parts = append(parts, k+": "+fmt.Sprint(v))
		}
	}
	if files, ok := in["files"].([]any); ok {
		var names []string
		for _, f := range files {
			if m, ok := f.(map[string]any); ok {
				if n, _ := m["name"].(string); n != "" {
					names = append(names, n)
				} else if n, _ := m["path"].(string); n != "" {
					names = append(names, n)
				}
			}
		}
		parts = append(parts, "files: "+strings.Join(names, ", "))
	}
	if len(parts) == 0 {
		compact, _ := json.Marshal(in) // keys in sorted order
		parts = append(parts, clip(string(compact), 300))
	}
	return clip(name+"  "+strings.Join(parts, "  "), 600)
}
