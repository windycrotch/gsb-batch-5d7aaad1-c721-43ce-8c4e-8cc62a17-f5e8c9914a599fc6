package agentrun

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
)

// LogDir is the folder in the node folder that keeps the full output of each
// agent run, next to the log the app shows, which has only the start of each
// text.
const LogDir = "agent-logs"

// HomeDir is the folder in the node folder where every run starts (Run.Home).
const HomeDir = "agent-home"

// sessionName is the name of a run's session: imece-worker:, the task and
// the start of its title (text from another node, on one line).
func sessionName(id, title string) string {
	title = strings.Join(strings.Fields(title), " ")
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60]) + "…"
	}
	return strings.TrimSpace("imece-worker:" + id + " " + title)
}

// runResult is how an agent run ended.
type runResult struct {
	err    string       // why the process failed, if it did
	effort proto.Effort // what the run took, as the agent reports it
}

// runOutput is the Output of one task's run: the runner's log and status.
type runOutput struct {
	r    *Runner
	task string
}

func (o runOutput) Log(kind, text string) { o.r.add(o.task, kind, text) }
func (o runOutput) ToolCall()             { o.r.set(func(s *Status) { s.ToolCalls++ }) }

// runAgent runs the agent once for the task and logs what it does. It renews
// the lease while the agent works, and ends the agent when the owner no
// longer counts the attempt.
func (r *Runner) runAgent(ctx context.Context, o Options, api *localapi.Client, ag Agent, bin string, env []string, job node.Job, workDir, prompt string, run int) runResult {
	id := job.Grant.Task.ID
	logs := filepath.Join(o.Dir, LogDir)
	home := filepath.Join(o.Dir, HomeDir)
	for _, d := range []string{logs, home} {
		if err := ensureDir(d); err != nil {
			return runResult{err: err.Error()}
		}
	}
	rawPath := filepath.Join(logs, fmt.Sprintf("%s-attempt%d-run%d-%s.log", id, job.Grant.Attempt, run, time.Now().UTC().Format("20060102T150405Z")))
	raw, err := os.OpenFile(rawPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return runResult{err: err.Error()}
	}
	defer raw.Close()

	actx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := ag.Command(actx, bin, Run{Home: home, WorkDir: workDir, Name: sessionName(id, job.Grant.Task.Title), Prompt: prompt})
	cmd.Env = env
	setGroup(cmd)
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = 10 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return runResult{err: err.Error()}
	}
	var stderr tail
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return runResult{err: "cannot start " + bin + ": " + err.Error()}
	}
	r.addf(id, "info", "Started %s (run %d). Full output: %s", ag.Name(), run, rawPath)

	// The lease: the runner sends the heartbeat, the agent never does.
	var lost bool
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		every := o.HeartbeatEvery
		if every <= 0 {
			every = 5 * time.Minute
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		// The first heartbeat goes at the start of the run: a run shorter
		// than one tick must renew the lease too, or a task whose runs keep
		// failing fast loses its lease while the agent works on it.
		for first := true; ; first = false {
			if !first {
				select {
				case <-actx.Done():
					return
				case <-tick.C:
				}
			}
			calls := r.Status().ToolCalls
			_, err := api.Heartbeat(actx, job.Owner, id, fmt.Sprintf("the agent works (%d tool calls)", calls))
			switch {
			case err == nil, actx.Err() != nil:
			case strings.Contains(err.Error(), "no longer counts this attempt"):
				r.add(id, "error", "The owner no longer counts this attempt (cancelled, or given to another worker). Ending the agent.")
				lost = true
				stop()
				return
			case strings.Contains(err.Error(), "no such running job"):
				return
			default:
				r.add(id, "error", "Heartbeat failed: "+err.Error()+" (the work goes on)")
			}
		}
	}()

	p := ag.Parser(runOutput{r: r, task: id})
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		_, _ = raw.Write(append(append([]byte(nil), line...), '\n'))
		p.Line(line)
	}
	werr := cmd.Wait()
	stop()
	hbWG.Wait()
	effort, failure := p.End()
	res := runResult{effort: effort}
	if lost {
		return res
	}
	if werr != nil && ctx.Err() == nil {
		res.err = werr.Error()
		if s := strings.TrimSpace(stderr.String()); s != "" {
			res.err += ": " + clip(s, 600)
		}
	}
	if failure != "" && res.err == "" {
		res.err = failure
	}
	return res
}

// tail keeps the last 8 KB written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 8<<10 {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-8<<10:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

var _ io.Writer = (*tail)(nil)

// clip shortens s to n bytes, on a rune boundary, and says that it did.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + fmt.Sprintf(" … (%d more bytes)", len(s)-n)
}

// count shows a token count: 950, 12.3k, 1.2M.
func count(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}
