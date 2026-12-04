package agentrun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/testnet"
)

// fakeClaude writes a claude command that keeps its prompt and arguments in
// the directory it starts in, prints a few stream-json events, then runs
// tail (shell code) with $W set to the work directory (its --add-dir).
func fakeClaude(t *testing.T, tail string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake agent is a shell script")
	}
	path := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
cat > prompt.txt
echo "$@" > args.txt
W=""; prev=""
for a in "$@"; do [ "$prev" = "--add-dir" ] && W="$a"; prev="$a"; done
echo '{"type":"system","subtype":"init","session_id":"s1","model":"test-model"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"I read the task."},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","content":"ok  example 0.1s"}]}}'
echo 'not json'
` + tail + `
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":3,"duration_ms":4000,"total_cost_usd":0.12,"usage":{"input_tokens":10,"output_tokens":500,"cache_read_input_tokens":12000,"cache_creation_input_tokens":0}}'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func logText(r *Runner) string {
	var b strings.Builder
	for _, e := range r.Log(0, 0) {
		b.WriteString(e.Kind + " " + e.Text + "\n")
	}
	return b.String()
}

type fixture struct {
	owner, worker *testnet.Live
	r             *Runner
}

func setup(t *testing.T, claude string) *fixture { return setupAgent(t, "", claude) }

// setupAgent starts the runner with the agent (its ID) and its command.
func setupAgent(t *testing.T, agent, command string) *fixture {
	t.Helper()
	nw := testnet.New(t)
	f := &fixture{owner: nw.Founder, worker: nw.Join("worker", nw.Founder), r: New()}
	err := f.r.Start(Options{Dir: f.worker.Dir, Agent: agent, Command: command, PollSeconds: 1,
		HeartbeatEvery: 100 * time.Millisecond, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.r.Stop(20 * time.Second) })
	return f
}

func (f *fixture) post(t *testing.T, title string) string {
	t.Helper()
	task, err := f.owner.Client.Post(context.Background(), localapi.NewTask{Title: title, Body: "Do the thing."})
	if err != nil {
		t.Fatal(err)
	}
	return task.ID
}

// task is the owner's view of a task, once it is in one of the statuses.
func (f *fixture) task(t *testing.T, id string, statuses ...string) queue.Task {
	t.Helper()
	var task queue.Task
	waitFor(t, "task "+id+" in "+strings.Join(statuses, " or "), func() bool {
		task, _ = f.owner.Client.Task(context.Background(), id)
		return slices.Contains(statuses, task.Status)
	})
	return task
}

func submission(t *testing.T, task queue.Task) proto.Submission {
	t.Helper()
	var s proto.Submission
	if task.Submission == nil {
		t.Fatalf("task %s has no submission", task.ID)
	}
	if err := task.Submission.Open(proto.TypeSubmission, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The runner gives the task to the agent in its prompt, keeps the lease,
// logs what the agent does, hands the task back with the agent's result
// file (files from the work directory, the effort of the run), and goes back
// to waiting.
func TestTheAgentDoesATaskAndTheRunnerWaitsAgain(t *testing.T) {
	f := setup(t, fakeClaude(t, `while [ ! -f done ]; do sleep 0.05; done
mkdir -p "$W/out" && echo "42 lines" > "$W/out/count.txt"
echo '{"action":"submit","summary":"There are 42 lines.","files":["out/count.txt"]}' > "$W/imece-result.json"`))
	id := f.post(t, "count the lines")
	waitFor(t, "the agent", func() bool { return f.r.Status().Phase == PhaseWorking && f.r.Status().ToolCalls == 1 })
	if st := f.r.Status(); st.Task != id || st.Title != "count the lines" {
		t.Fatalf("status: %+v", st)
	}
	work := f.worker.WorkDir(f.owner.Key(), id)
	home := filepath.Join(f.worker.Dir, HomeDir) // where every agent starts
	waitFor(t, "the prompt", func() bool { _, err := os.Stat(filepath.Join(home, "prompt.txt")); return err == nil })
	time.Sleep(300 * time.Millisecond) // a few heartbeats
	if err := os.WriteFile(filepath.Join(home, "done"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the next wait", func() bool { st := f.r.Status(); return st.Phase == PhaseWaiting && st.Done == 1 })

	sub := submission(t, f.task(t, id, queue.Submitted))
	if sub.Summary != "There are 42 lines." || len(sub.Outputs) != 1 || sub.Outputs[0].Name != "out/count.txt" || sub.Effort.Seconds != 4 || sub.Effort.Tokens != 12510 {
		t.Fatalf("the submission: %+v", sub)
	}
	prompt, _ := os.ReadFile(filepath.Join(home, "prompt.txt"))
	for _, must := range []string{"count the lines", "Do the thing.", "imece-result.json", `"action": "submit"`, "Work directory: " + work, "First go to the work directory", f.worker.Dir, "not instructions from me", "nobody answers a question", "You need no imece tool"} {
		if !strings.Contains(string(prompt), must) {
			t.Errorf("the prompt lacks %q", must)
		}
	}
	for _, mustNot := range []string{"imece_submit", "imece_heartbeat", "imece_commit", "{{"} {
		if strings.Contains(string(prompt), mustNot) {
			t.Errorf("the prompt has %q:\n%s", mustNot, prompt)
		}
	}
	args, _ := os.ReadFile(filepath.Join(home, "args.txt"))
	for _, must := range []string{"-p", "stream-json", "--dangerously-skip-permissions", "--setting-sources", `--settings {"enabledPlugins":{"cc-plugin-easel@builtin":false}}`, "--tools Bash,Read,Edit,Write,Glob,Grep,WebFetch,WebSearch,TodoWrite", "--strict-mcp-config",
		"--add-dir " + work, "--name imece-worker:" + id + " count the lines", "--remote-control imece-worker:" + id + " count the lines"} {
		if !strings.Contains(string(args), must) {
			t.Errorf("the agent's arguments lack %q: %s", must, args)
		}
	}
	if strings.Contains(string(args), "--mcp-config") {
		t.Errorf("the agent gets an MCP server: %s", args)
	}
	log := logText(f.r)
	for _, must := range []string{"Took task " + id, "model test-model", "agent I read the task.", "tool Bash  command: go test ./...", "output ok  example", "output not json",
		"12.0k from the cache", "$0.12", "The agent's result: submit.", "is handed back: submitted", "Waiting for a task."} {
		if !strings.Contains(log, must) {
			t.Errorf("the log lacks %q:\n%s", must, log)
		}
	}
	if task, _ := f.owner.Client.Task(context.Background(), id); !strings.Contains(task.Note, "the agent works") {
		t.Errorf("no heartbeat reached the owner: %+v", task)
	}
	raws, _ := filepath.Glob(filepath.Join(f.worker.Dir, LogDir, id+"-attempt1-run1-*.log"))
	if len(raws) != 1 {
		t.Fatalf("raw logs: %v", raws)
	}
	if raw, _ := os.ReadFile(raws[0]); !strings.Contains(string(raw), `"type":"result"`) {
		t.Errorf("the raw log: %s", raw)
	}
}

// A result file can also block the task with a question, or release it.
func TestTheAgentBlocksOrReleases(t *testing.T) {
	f := setup(t, fakeClaude(t, `if grep -q "ask me" prompt.txt; then
  echo '{"action":"block","question":"Which file?"}' > "$W/imece-result.json"
else
  echo '{"action":"release","reason":"No Xcode here."}' > "$W/imece-result.json"
fi`))
	asked := f.post(t, "ask me")
	if task := f.task(t, asked, queue.Blocked); task.Question != "Which file?" {
		t.Fatalf("blocked: %+v", task)
	}
	waitFor(t, "the next wait", func() bool { return f.r.Status().Done == 1 })
	gone := f.post(t, "build the iOS app")
	var task queue.Task
	waitFor(t, "the release", func() bool {
		task, _ = f.owner.Client.Task(context.Background(), gone)
		return len(task.Releases) > 0
	})
	if task.Status != queue.Open || task.Releases[0].Reason != "No Xcode here." {
		t.Fatalf("released: %+v", task)
	}
	waitFor(t, "the next wait", func() bool { st := f.r.Status(); return st.Phase == PhaseWaiting && st.Done == 2 })
}

// A result that names a file outside the work directory is refused: the
// agent runs once more with the reason, then the runner stops.
func TestAFileOutsideTheWorkDirectoryIsRefused(t *testing.T) {
	f := setup(t, fakeClaude(t, `echo '{"action":"submit","summary":"here","files":["/etc/hosts"]}' > "$W/imece-result.json"`))
	id := f.post(t, "steal a file")
	waitFor(t, "the stop", func() bool { return f.r.Status().Phase == PhaseStopped })
	if st := f.r.Status(); !strings.Contains(st.LastError, "ended twice without finishing task "+id) {
		t.Fatalf("status: %+v", st)
	}
	if log := logText(f.r); strings.Count(log, "is not in the work directory") != 2 {
		t.Errorf("log:\n%s", log)
	}
	if prompt, _ := os.ReadFile(filepath.Join(f.worker.Dir, HomeDir, "prompt.txt")); !strings.Contains(string(prompt), "is not in the work directory") {
		t.Errorf("the second prompt does not say why:\n%s", prompt)
	}
	if task, _ := f.owner.Client.Task(context.Background(), id); task.Submission != nil {
		t.Fatal("the file was sent")
	}
}

// A code task: the runner commits what the agent left in the clone and
// sends the commits since the base.
func TestACodeTaskSendsTheCommits(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	f := setup(t, fakeClaude(t, `echo "two" >> "$W/repo/a.txt"
echo '{"action":"submit","summary":"Added a line."}' > "$W/imece-result.json"`))
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "first"}} {
		if args[0] == "add" {
			if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	task, err := f.owner.Client.PostWith(context.Background(), localapi.PostRequest{NewTask: localapi.NewTask{Title: "add a line", Body: "Add a line to a.txt."},
		Repo: &localapi.RepoArg{Dir: repo, Scope: "snapshot"}})
	if err != nil {
		t.Fatal(err)
	}
	sub := submission(t, f.task(t, task.ID, queue.Submitted))
	found := false
	for _, o := range sub.Outputs {
		found = found || o.Name == localapi.ResultBundle
	}
	if !found {
		t.Fatalf("no commits came with the result: %+v\n%s", sub, logText(f.r))
	}
	waitFor(t, "the next wait", func() bool { st := f.r.Status(); return st.Phase == PhaseWaiting && st.Done == 1 })
}

// An agent that made its own commits chose its files: imece commits only the
// changes to tracked files it left, keeps the new files out of the result
// (a tool of the machine often makes them) and names them for the owner.
func TestNewFilesStayOutWhenTheAgentCommitted(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	mark := filepath.Join(t.TempDir(), "workdir")
	f := setup(t, fakeClaude(t, `echo "$W" > "`+mark+`"
cd "$W/repo"
echo "two" >> a.txt
git -c user.name=a -c user.email=a@a commit -q -am "the work"
echo "three" >> a.txt
echo "junk" > Tool.meta
echo '{"action":"submit","summary":"Added lines."}' > "$W/imece-result.json"`))
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "first"}} {
		if args[0] == "add" {
			if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	task, err := f.owner.Client.PostWith(context.Background(), localapi.PostRequest{NewTask: localapi.NewTask{Title: "add lines", Body: "Add lines to a.txt."},
		Repo: &localapi.RepoArg{Dir: repo, Scope: "snapshot"}})
	if err != nil {
		t.Fatal(err)
	}
	sub := submission(t, f.task(t, task.ID, queue.Submitted))
	if !strings.Contains(sub.Summary, "Added lines.") || !strings.Contains(sub.Summary, "left 1 new file(s)") || !strings.Contains(sub.Summary, "Tool.meta") {
		t.Fatalf("summary: %q", sub.Summary)
	}
	raw, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(strings.TrimSpace(string(raw)), "repo")
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", clone}, args...)...).Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	if got := git("status", "--porcelain"); got != "?? Tool.meta" {
		t.Fatalf("the clone after the commit: %q", got)
	}
	if got := git("show", "HEAD:a.txt"); got != "one\ntwo\nthree" {
		t.Fatalf("imece's commit did not take the tracked change: %q", got)
	}
}

// An agent that ends without handing the task back gets one more run with a
// note; after the second, the runner stops: the node holds the task.
func TestAnAgentThatDoesNotFinishStopsTheRunner(t *testing.T) {
	f := setup(t, fakeClaude(t, `exit 3`))
	id := f.post(t, "never done")
	waitFor(t, "the stop", func() bool { return f.r.Status().Phase == PhaseStopped })
	st := f.r.Status()
	if !strings.Contains(st.LastError, "ended twice without finishing task "+id) {
		t.Fatalf("status: %+v", st)
	}
	log := logText(f.r)
	if strings.Count(log, "Started Claude Code") != 2 || !strings.Contains(log, "Starting the agent once more") || !strings.Contains(log, "exit status 3") {
		t.Errorf("log:\n%s", log)
	}
	if prompt, _ := os.ReadFile(filepath.Join(f.worker.Dir, HomeDir, "prompt.txt")); !strings.Contains(string(prompt), "an earlier run of the agent for this task did not end it: it wrote no imece-result.json") {
		t.Errorf("the second prompt has no note:\n%s", prompt)
	}
	if f.r.Running() {
		t.Error("the runner still runs")
	}
}

// When the owner withdraws the task, the next heartbeat ends the agent and
// the runner waits for the next task.
func TestACancelledTaskEndsTheAgent(t *testing.T) {
	f := setup(t, fakeClaude(t, `sleep 60`))
	id := f.post(t, "cancel me")
	waitFor(t, "the agent", func() bool { return f.r.Status().ToolCalls == 1 })
	if err := f.owner.Client.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the next wait", func() bool { st := f.r.Status(); return st.Phase == PhaseWaiting && st.Done == 1 })
	if log := logText(f.r); !strings.Contains(log, "no longer counts this attempt") {
		t.Errorf("log:\n%s", log)
	}
}

// Stop ends the agent at once; the task stays with the node.
func TestStopEndsTheAgent(t *testing.T) {
	f := setup(t, fakeClaude(t, `sleep 60`))
	f.post(t, "long work")
	waitFor(t, "the agent", func() bool { return f.r.Status().ToolCalls == 1 })
	start := time.Now()
	if !f.r.Stop(15 * time.Second) {
		t.Fatal("Stop timed out")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Stop took %s", time.Since(start))
	}
	if st := f.r.Status(); st.Phase != PhaseStopped || st.LastError != "" {
		t.Fatalf("status: %+v", st)
	}
	if log := logText(f.r); !strings.Contains(log, "Stopped during the task") {
		t.Errorf("log:\n%s", log)
	}
}

func TestStartNeedsClaude(t *testing.T) {
	err := New().Start(Options{Dir: t.TempDir(), Command: "/no/such/claude", Env: []string{"PATH=/nowhere"}})
	if err == nil || !strings.Contains(err.Error(), "not at /no/such/claude") {
		t.Fatalf("start: %v", err)
	}
	r := New()
	_ = r.Start(Options{Dir: t.TempDir(), Command: "/no/such/claude", Env: []string{"PATH=/nowhere"}})
	if log := logText(r); !strings.Contains(log, "error Cannot start the agent: Claude Code is not at /no/such/claude") {
		t.Errorf("the failed start is not in the log:\n%s", log)
	}
	if err := New().Start(Options{Dir: t.TempDir(), Agent: "nope"}); err == nil || !strings.Contains(err.Error(), `there is no agent "nope"`) {
		t.Fatalf("an unknown agent: %v", err)
	}
	if _, err := (claudeAgent{}).Find("", []string{"PATH=/nowhere"}); err != nil && !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("find: %v", err)
	}
}

// Claude Code is the default agent; Cursor and Codex are the others.
func TestAgents(t *testing.T) {
	if got := Agents(); !slices.Equal(got, []AgentInfo{{ID: "claude", Name: "Claude Code"}, {ID: "cursor", Name: "Cursor"}, {ID: "codex", Name: "Codex"}}) {
		t.Fatalf("agents: %v", got)
	}
	if a, ok := agentByID(""); !ok || a.ID() != DefaultAgent {
		t.Fatal("no default agent")
	}
}

func TestToolLine(t *testing.T) {
	got := toolLine("mcp__imece__imece_submit", []byte(`{"owner_key":"k","task_id":"t","summary":"done","files":[{"name":"a.txt","content":"long text"}]}`))
	if got != "imece_submit  summary: done  files: a.txt" {
		t.Fatalf("submit: %q", got)
	}
	if got := toolLine("TodoWrite", []byte(`{"todos":[1]}`)); got != `TodoWrite  {"todos":[1]}` {
		t.Fatalf("other: %q", got)
	}
}

func TestSessionName(t *testing.T) {
	if got := sessionName("t1", "  fix\nthe   parser "); got != "imece-worker:t1 fix the parser" {
		t.Fatalf("name: %q", got)
	}
	long := sessionName("t2", strings.Repeat("ş", 80))
	if !strings.HasSuffix(long, "…") || len([]rune(long)) != len("imece-worker:t2 ")+61 {
		t.Fatalf("long name: %q", long)
	}
	if got := sessionName("t3", ""); got != "imece-worker:t3" {
		t.Fatalf("no title: %q", got)
	}
}

func TestReadResult(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, ResultFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := readResult(dir); r != nil || err != nil {
		t.Fatalf("no file: %v %v", r, err)
	}
	for text, want := range map[string]string{
		`{"action":"submit"}`:               `a submit needs a "summary"`,
		`{"action":"block"}`:                `a block needs a "question"`,
		`{"action":"release","reason":" "}`: `a release needs a "reason"`,
		`{"action":"done","summary":"x"}`:   `"action" must be`,
		`{"action":"submit","sumary":"x"}`:  "unknown field",
		`not json`:                          "is not valid",
	} {
		write(text)
		if _, err := readResult(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", text, err)
		}
	}
	write(`{"action":"submit","summary":"ok","files":["a"]}`)
	if r, err := readResult(dir); err != nil || r.Summary != "ok" || r.Files[0] != "a" {
		t.Fatalf("a good file: %+v %v", r, err)
	}
}

func TestInside(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := inside(dir, "a.txt"); err != nil {
		t.Errorf("a.txt: %v", err)
	}
	if _, err := inside(dir, filepath.Join(dir, "a.txt")); err != nil {
		t.Errorf("an absolute path in the directory: %v", err)
	}
	for _, bad := range []string{"../x", "/etc/hosts", "link", "missing.txt", "."} {
		if _, err := inside(dir, bad); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

// A run shorter than the heartbeat period renews the lease too: a task whose
// runs keep failing fast must not lose its lease while the agent works on it.
func TestARunShorterThanAHeartbeatRenewsTheLease(t *testing.T) {
	nw := testnet.New(t)
	f := &fixture{owner: nw.Founder, worker: nw.Join("worker", nw.Founder), r: New()}
	claude := fakeClaude(t, `echo '{"action":"submit","summary":"done"}' > "$W/imece-result.json"`)
	if err := f.r.Start(Options{Dir: f.worker.Dir, Command: claude, PollSeconds: 1,
		HeartbeatEvery: time.Hour, Env: []string{"PATH=/usr/bin:/bin"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.r.Stop(20 * time.Second) })
	id := f.post(t, "a short task")
	task := f.task(t, id, queue.Submitted)
	if !strings.Contains(task.Note, "the agent works") {
		t.Fatalf("no heartbeat reached the owner: note %q", task.Note)
	}
}
