package agentrun

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"imece/internal/queue"
)

// cursorStream is the output of a Cursor CLI run, in the shape that
// cursor-agent 2026.09.28 prints (fields that the parser does not read are
// cut): a read, a shell command that fails, a grep, a write, the answer.
var cursorStream = []string{
	`{"type":"system","subtype":"init","apiKeySource":"login","cwd":"/home","session_id":"c1","model":"Auto Balance","permissionMode":"default"}`,
	`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"the prompt"}]},"session_id":"c1"}`,
	`{"type":"thinking","subtype":"delta","text":"Let me read","session_id":"c1","timestamp_ms":1}`,
	`{"type":"thinking","subtype":"completed","session_id":"c1","timestamp_ms":2}`,
	`{"type":"tool_call","subtype":"started","call_id":"t1","tool_call":{"readToolCall":{"args":{"path":"/w/a.txt"}},"toolCallId":"t1"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"completed","call_id":"t1","tool_call":{"readToolCall":{"args":{"path":"/w/a.txt"},"result":{"success":{"content":"hello\n","isEmpty":false,"totalLines":2,"path":"/w/a.txt"}}},"toolCallId":"t1"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"started","call_id":"t2","tool_call":{"shellToolCall":{"args":{"command":"wc -c a.txt; ls /nonexistent","workingDirectory":"/w","timeout":30000,"simpleCommands":["wc","ls"]}},"toolCallId":"t2"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"completed","call_id":"t2","tool_call":{"shellToolCall":{"args":{"command":"wc -c a.txt; ls /nonexistent"},"result":{"failure":{"command":"wc -c a.txt; ls /nonexistent","exitCode":1,"signal":"","stdout":"6\n","stderr":"ls: /nonexistent: No such file or directory\n","interleavedOutput":"6\nls: /nonexistent: No such file or directory\n","aborted":false},"isBackground":false}},"toolCallId":"t2"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"started","call_id":"t3","tool_call":{"grepToolCall":{"args":{"pattern":"hello","path":"/w/a.txt"}},"toolCallId":"t3"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"completed","call_id":"t3","tool_call":{"grepToolCall":{"args":{"pattern":"hello","path":"/w/a.txt"},"result":{"success":{"pattern":"hello","outputMode":"content","workspaceResults":{}}}},"toolCallId":"t3"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"started","call_id":"t4","tool_call":{"editToolCall":{"args":{"path":"/w/out.txt","streamContent":"the whole text of the file"}},"toolCallId":"t4"},"session_id":"c1"}`,
	`{"type":"tool_call","subtype":"completed","call_id":"t4","tool_call":{"editToolCall":{"args":{"path":"/w/out.txt","streamContent":"the whole text of the file"},"result":{"success":{"path":"/w/out.txt","linesAdded":1,"linesRemoved":0,"message":"Wrote contents to /w/out.txt"}}},"toolCallId":"t4"},"session_id":"c1"}`,
	`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"I wrote done to out.txt."}]},"session_id":"c1"}`,
	`not json`,
	`{"type":"result","subtype":"success","duration_ms":7231,"duration_api_ms":7231,"is_error":false,"result":"I wrote done to out.txt.","session_id":"c1","request_id":"r1","usage":{"inputTokens":8,"outputTokens":777,"cacheReadTokens":57651,"cacheWriteTokens":16468}}`,
}

type logged struct {
	lines []string
	calls int
}

func (l *logged) Log(kind, text string) { l.lines = append(l.lines, kind+" "+text) }
func (l *logged) ToolCall()             { l.calls++ }

func TestCursorParser(t *testing.T) {
	var out logged
	p := cursorAgent{}.Parser(&out)
	for _, line := range cursorStream {
		p.Line([]byte(line))
	}
	want := []string{
		"info Cursor session c1, model Auto Balance.",
		"tool Read  path: /w/a.txt",
		"output hello",
		"tool Shell  command: wc -c a.txt; ls /nonexistent",
		"error exit status 1: 6\nls: /nonexistent: No such file or directory",
		"tool Grep  path: /w/a.txt  pattern: hello",
		"tool Edit  path: /w/out.txt",
		"output Wrote contents to /w/out.txt",
		"agent I wrote done to out.txt.",
		"output not json",
		"result The agent ended after 7s: 74.1k tokens in (57.7k from the cache), 777 out.",
	}
	if strings.Join(out.lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the log:\n%s\n\nwant:\n%s", strings.Join(out.lines, "\n"), strings.Join(want, "\n"))
	}
	if out.calls != 4 {
		t.Errorf("tool calls: %d", out.calls)
	}
	effort, failure := p.End()
	if effort.Seconds != 8 || effort.Tokens != 8+57651+16468+777 || failure != "" {
		t.Errorf("end: %+v %q", effort, failure)
	}
}

func TestCursorParserError(t *testing.T) {
	var out logged
	p := cursorAgent{}.Parser(&out)
	p.Line([]byte(`{"type":"tool_call","subtype":"completed","tool_call":{"writeToolCall":{"args":{"path":"/x"},"result":{"error":{"message":"no access"}}}}}`))
	p.Line([]byte(`{"type":"result","subtype":"error","is_error":true,"result":"the model is not there","duration_ms":10,"usage":{}}`))
	if _, failure := p.End(); failure != "error the model is not there" {
		t.Errorf("failure: %q", failure)
	}
	log := strings.Join(out.lines, "\n")
	for _, must := range []string{`error error: {"message":"no access"}`, "error Cursor reports an error: error the model is not there"} {
		if !strings.Contains(log, must) {
			t.Errorf("the log lacks %q:\n%s", must, log)
		}
	}
}

// fakeCursor writes a cursor-agent command that keeps its prompt and
// arguments in the directory it starts in, prints cursorStream, and writes
// a submit result in its --add-dir.
func fakeCursor(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	path := filepath.Join(t.TempDir(), "cursor-agent")
	var b strings.Builder
	b.WriteString(`#!/bin/sh
cat > prompt.txt
echo "$@" > args.txt
W=""; prev=""
for a in "$@"; do [ "$prev" = "--add-dir" ] && W="$a"; prev="$a"; done
`)
	for _, line := range cursorStream {
		b.WriteString("echo '" + line + "'\n")
	}
	b.WriteString(`echo 42 > "$W/count.txt"
echo '{"action":"submit","summary":"There are 42 lines.","files":["count.txt"]}' > "$W/imece-result.json"
`)
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// The runner starts Cursor headless for a task and hands the task back.
func TestCursorDoesATask(t *testing.T) {
	f := setupAgent(t, "cursor", fakeCursor(t))
	id := f.post(t, "count the lines")
	sub := submission(t, f.task(t, id, queue.Submitted))
	if sub.Summary != "There are 42 lines." || len(sub.Outputs) != 1 || sub.Outputs[0].Name != "count.txt" || sub.Effort.Seconds != 8 || sub.Effort.Tokens != 74904 {
		t.Fatalf("the submission: %+v", sub)
	}
	home := filepath.Join(f.worker.Dir, HomeDir)
	args, _ := os.ReadFile(filepath.Join(home, "args.txt"))
	for _, must := range []string{"-p --output-format stream-json", "--force", "--trust", "--sandbox disabled", "--add-dir "} {
		if !strings.Contains(string(args), must) {
			t.Errorf("the agent's arguments lack %q: %s", must, args)
		}
	}
	if prompt, _ := os.ReadFile(filepath.Join(home, "prompt.txt")); !strings.Contains(string(prompt), "count the lines") {
		t.Errorf("the prompt: %s", prompt)
	}
	log := logText(f.r)
	for _, must := range []string{"Started Cursor", "Cursor session c1", "tool Shell  command: wc -c", "The agent's result: submit."} {
		if !strings.Contains(log, must) {
			t.Errorf("the log lacks %q:\n%s", must, log)
		}
	}
}

func TestCursorFind(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "cursor-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := (cursorAgent{}).Find("", []string{"PATH=" + dir}); err != nil || got != bin {
		t.Fatalf("find: %q %v", got, err)
	}
	if _, err := (cursorAgent{}).Find("/no/such/cursor-agent", nil); err == nil || !strings.Contains(err.Error(), "Cursor is not at") {
		t.Fatalf("a wrong path: %v", err)
	}
}
