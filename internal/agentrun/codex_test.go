package agentrun

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"imece/internal/queue"
)

// codexStream is the output of a Codex CLI run, in the shape that codex-cli
// 0.173.0 prints: a message, a shell command that fails, a change of files,
// a plan, the answer.
var codexStream = []string{
	`{"type":"thread.started","thread_id":"x1"}`,
	`{"type":"turn.started"}`,
	`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"I will read a.txt."}}`,
	`{"type":"item.completed","item":{"id":"item_r","type":"reasoning","text":"Let me think"}}`,
	`{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"/bin/zsh -lc 'wc -c a.txt; ls /nonexistent'","aggregated_output":"","exit_code":null,"status":"in_progress"}}`,
	`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"/bin/zsh -lc 'wc -c a.txt; ls /nonexistent'","aggregated_output":"      12 a.txt\nls: /nonexistent: No such file or directory\n","exit_code":1,"status":"failed"}}`,
	`{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"/bin/zsh -lc 'cat a.txt'","aggregated_output":"","exit_code":null,"status":"in_progress"}}`,
	`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"/bin/zsh -lc 'cat a.txt'","aggregated_output":"hello\n","exit_code":0,"status":"completed"}}`,
	`{"type":"item.started","item":{"id":"item_3","type":"file_change","changes":[{"path":"/w/a.txt","kind":"update"},{"path":"/w/b.txt","kind":"add"}],"status":"in_progress"}}`,
	`{"type":"item.completed","item":{"id":"item_3","type":"file_change","changes":[{"path":"/w/a.txt","kind":"update"},{"path":"/w/b.txt","kind":"add"}],"status":"completed"}}`,
	`{"type":"item.completed","item":{"id":"item_4","type":"todo_list","items":[{"text":"count","completed":true},{"text":"write","completed":false}]}}`,
	`{"type":"item.completed","item":{"id":"item_5","type":"agent_message","text":"I wrote done to out.txt."}}`,
	`not json`,
	`{"type":"turn.completed","usage":{"input_tokens":46151,"cached_input_tokens":41600,"cache_write_input_tokens":0,"output_tokens":218,"reasoning_output_tokens":0}}`,
}

func TestCodexParser(t *testing.T) {
	var out logged
	p := codexAgent{}.Parser(&out).(*codexParser)
	at := p.start.Add(7231 * time.Millisecond)
	p.now = func() time.Time { return at }
	for _, line := range codexStream {
		p.Line([]byte(line))
	}
	want := []string{
		"info Codex session x1.",
		"agent I will read a.txt.",
		"tool Shell  command: /bin/zsh -lc 'wc -c a.txt; ls /nonexistent'",
		"error exit status 1: 12 a.txt\nls: /nonexistent: No such file or directory",
		"tool Shell  command: /bin/zsh -lc 'cat a.txt'",
		"output hello",
		"tool Edit  /w/a.txt (update), /w/b.txt (add)",
		"agent Plan:\n[x] count\n[ ] write",
		"agent I wrote done to out.txt.",
		"output not json",
		"result The agent ended after 7s: 46.2k tokens in (41.6k from the cache), 218 out.",
	}
	if strings.Join(out.lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the log:\n%s\n\nwant:\n%s", strings.Join(out.lines, "\n"), strings.Join(want, "\n"))
	}
	if out.calls != 3 {
		t.Errorf("tool calls: %d", out.calls)
	}
	effort, failure := p.End()
	if effort.Seconds != 8 || effort.Tokens != 46151+218 || failure != "" {
		t.Errorf("end: %+v %q", effort, failure)
	}
}

func TestCodexParserError(t *testing.T) {
	var out logged
	p := codexAgent{}.Parser(&out)
	p.Line([]byte(`{"type":"item.started","item":{"type":"mcp_tool_call","server":"s","tool":"t","arguments":{"path":"/x"},"status":"in_progress"}}`))
	p.Line([]byte(`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"s","tool":"t","arguments":{"path":"/x"},"error":{"message":"no access"},"status":"failed"}}`))
	p.Line([]byte(`{"type":"error","message":"Reconnecting... 1/5"}`))
	p.Line([]byte(`{"type":"turn.failed","error":{"message":"the model is not there"}}`))
	if _, failure := p.End(); failure != "the model is not there" {
		t.Errorf("failure: %q", failure)
	}
	log := strings.Join(out.lines, "\n")
	for _, must := range []string{"tool s.t  path: /x", `error {"message":"no access"}`, "error Reconnecting... 1/5", "error Codex reports an error: the model is not there"} {
		if !strings.Contains(log, must) {
			t.Errorf("the log lacks %q:\n%s", must, log)
		}
	}
}

// fakeCodex writes a codex command that keeps its prompt and arguments in
// the directory it starts in, prints codexStream, and writes a submit
// result in its --add-dir.
func fakeCodex(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	path := filepath.Join(t.TempDir(), "codex")
	var b strings.Builder
	b.WriteString(`#!/bin/sh
cat > prompt.txt
echo "$@" > args.txt
W=""; prev=""
for a in "$@"; do [ "$prev" = "--add-dir" ] && W="$a"; prev="$a"; done
`)
	for _, line := range codexStream {
		b.WriteString("echo '" + strings.ReplaceAll(line, "'", `'\''`) + "'\n")
	}
	b.WriteString(`echo 42 > "$W/count.txt"
echo '{"action":"submit","summary":"There are 42 lines.","files":["count.txt"]}' > "$W/imece-result.json"
`)
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// The runner starts Codex headless for a task and hands the task back.
func TestCodexDoesATask(t *testing.T) {
	f := setupAgent(t, "codex", fakeCodex(t))
	id := f.post(t, "count the lines")
	sub := submission(t, f.task(t, id, queue.Submitted))
	if sub.Summary != "There are 42 lines." || len(sub.Outputs) != 1 || sub.Outputs[0].Name != "count.txt" || sub.Effort.Tokens != 46369 {
		t.Fatalf("the submission: %+v", sub)
	}
	home := filepath.Join(f.worker.Dir, HomeDir)
	args, _ := os.ReadFile(filepath.Join(home, "args.txt"))
	for _, must := range []string{"exec --json", "--dangerously-bypass-approvals-and-sandbox", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--ephemeral", "--add-dir "} {
		if !strings.Contains(string(args), must) {
			t.Errorf("the agent's arguments lack %q: %s", must, args)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(string(args)), " -") {
		t.Errorf("the prompt does not come on the input: %s", args)
	}
	if prompt, _ := os.ReadFile(filepath.Join(home, "prompt.txt")); !strings.Contains(string(prompt), "count the lines") {
		t.Errorf("the prompt: %s", prompt)
	}
	log := logText(f.r)
	for _, must := range []string{"Started Codex", "Codex session x1", "tool Shell  command: /bin/zsh", "The agent's result: submit."} {
		if !strings.Contains(log, must) {
			t.Errorf("the log lacks %q:\n%s", must, log)
		}
	}
}

func TestCodexFind(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := (codexAgent{}).Find("", []string{"PATH=" + dir}); err != nil || got != bin {
		t.Fatalf("find: %q %v", got, err)
	}
	if _, err := (codexAgent{}).Find("/no/such/codex", nil); err == nil || !strings.Contains(err.Error(), "Codex is not at") {
		t.Fatalf("a wrong path: %v", err)
	}
}
