package agentrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"imece/internal/proto"
)

// cursorAgent is the Cursor CLI, headless (cursor-agent -p).
type cursorAgent struct{}

func (cursorAgent) ID() string   { return "cursor" }
func (cursorAgent) Name() string { return "Cursor" }

func (cursorAgent) Find(given string, env []string) (string, error) {
	usual := append(usualCommands("cursor-agent"), "/opt/homebrew/bin/cursor-agent", "/usr/local/bin/cursor-agent")
	return findCommand("Cursor", "cursor-agent", given, env, usual)
}

// Command starts the Cursor CLI in Run.Home, the same folder for every task,
// as for Claude Code; the work directory comes with --add-dir, and the
// prompt sends the agent there.
//
//   - --force runs every tool call with no question (nobody answers one),
//     --trust trusts the folder with no question, and --sandbox disabled
//     runs commands as the user does, whatever the user's own Cursor
//     settings say: a task needs the network (go, npm, git) and writes in
//     its work directory.
//   - The Cursor CLI has no switch to keep the user's own settings out
//     (rules, hooks, MCP servers), as --setting-sources "" does for Claude
//     Code, or to give the agent fewer tools.
//   - The CLI has no session names; Run.Name is not used.
func (cursorAgent) Command(ctx context.Context, bin string, run Run) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, "-p",
		"--output-format", "stream-json",
		"--force", "--trust", "--sandbox", "disabled",
		"--add-dir", run.WorkDir)
	cmd.Dir = run.Home
	cmd.Stdin = strings.NewReader(run.Prompt)
	return cmd
}

func (cursorAgent) Parser(out Output) Parser { return &cursorParser{out: out} }

// ---------- the Cursor CLI's stream-json ----------

// cursorEvent is one line of `cursor-agent -p --output-format stream-json`.
// Thinking events (type thinking) are left out of the log.
type cursorEvent struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	Model     string `json:"model"`
	SessionID string `json:"session_id"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// ToolCall holds one key <kind>ToolCall (shellToolCall, readToolCall,
	// editToolCall, grepToolCall, ...) with the call's args and, when the
	// call is completed, its result; the other keys are about the call.
	ToolCall   map[string]json.RawMessage `json:"tool_call"`
	Result     string                     `json:"result"`
	IsError    bool                       `json:"is_error"`
	DurationMS int64                      `json:"duration_ms"`
	Usage      struct {
		Input      int64 `json:"inputTokens"`
		Output     int64 `json:"outputTokens"`
		CacheRead  int64 `json:"cacheReadTokens"`
		CacheWrite int64 `json:"cacheWriteTokens"`
	} `json:"usage"`
}

type cursorCall struct {
	Args   json.RawMessage            `json:"args"`
	Result map[string]json.RawMessage `json:"result"`
}

type cursorParser struct {
	out     Output
	failure string
	effort  proto.Effort
}

func (p *cursorParser) End() (proto.Effort, string) { return p.effort, p.failure }

func (p *cursorParser) Line(raw []byte) {
	var ev cursorEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		if s := strings.TrimSpace(string(raw)); s != "" {
			p.out.Log("output", clip(s, 600))
		}
		return
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" {
			p.out.Log("info", fmt.Sprintf("Cursor session %s, model %s.", ev.SessionID, ev.Model))
		}
	case "assistant":
		for _, b := range blocks(ev.Message.Content) {
			if s := strings.TrimSpace(b.Text); b.Type == "text" && s != "" {
				p.out.Log("agent", clip(s, 4000))
			}
		}
	case "tool_call":
		name, call := cursorToolCall(ev.ToolCall)
		switch ev.Subtype {
		case "started":
			p.out.ToolCall()
			p.out.Log("tool", toolLine(name, call.Args))
		case "completed":
			if kind, s := cursorResult(call.Result); s != "" {
				p.out.Log(kind, clip(s, 800))
			}
		}
	case "result":
		in := ev.Usage.Input + ev.Usage.CacheRead + ev.Usage.CacheWrite
		p.effort = proto.Effort{Seconds: (ev.DurationMS + 999) / 1000, Tokens: in + ev.Usage.Output}
		p.out.Log("result", fmt.Sprintf("The agent ended after %s: %s tokens in (%s from the cache), %s out.",
			(time.Duration(ev.DurationMS)*time.Millisecond).Round(time.Second),
			count(in), count(ev.Usage.CacheRead), count(ev.Usage.Output)))
		if ev.IsError || (ev.Subtype != "" && ev.Subtype != "success") {
			p.failure = strings.TrimSpace(ev.Subtype + " " + clip(ev.Result, 600))
			p.out.Log("error", "Cursor reports an error: "+p.failure)
		}
	}
}

// cursorToolCall finds the call in a tool_call: its kind, as a tool name
// (shellToolCall is Shell), and its args and result.
func cursorToolCall(tc map[string]json.RawMessage) (string, cursorCall) {
	for k, v := range tc {
		kind, ok := strings.CutSuffix(k, "ToolCall")
		if !ok || kind == "" {
			continue
		}
		var call cursorCall
		_ = json.Unmarshal(v, &call)
		r, n := utf8.DecodeRuneInString(kind)
		return string(unicode.ToUpper(r)) + kind[n:], call
	}
	return "tool", cursorCall{}
}

// cursorResult is a tool's answer for the log: the output of a success, or
// an error with what the tool says of it. A success with no text of its own
// (a grep, for example) gives "".
func cursorResult(r map[string]json.RawMessage) (kind, text string) {
	if raw, ok := r["success"]; ok {
		return "output", resultField(raw)
	}
	if raw, ok := r["failure"]; ok {
		var f struct {
			ExitCode *int `json:"exitCode"`
		}
		_ = json.Unmarshal(raw, &f)
		s := resultField(raw)
		if s == "" {
			s = compact(raw)
		}
		if f.ExitCode != nil {
			s = fmt.Sprintf("exit status %d: %s", *f.ExitCode, s)
		}
		return "error", s
	}
	for k, raw := range r { // another outcome: an error, a rejected call
		if k != "isBackground" {
			return "error", k + ": " + compact(raw)
		}
	}
	return "output", ""
}

// resultFields are the fields of a result that hold its text, in order of
// choice: a command's output, a file's content, a message.
var resultFields = []string{"interleavedOutput", "stdout", "stderr", "content", "message", "error"}

func resultField(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range resultFields {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func compact(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return clip(string(raw), 300)
	}
	b, _ := json.Marshal(v)
	return clip(string(b), 300)
}
