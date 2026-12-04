// Package agentrun does the tasks a node takes with an agent, one task after
// another, and costs no model turn while it waits. The loop is code, not a
// prompt: it waits for a task in the node (a long poll of the local API), fetches
// the task's files, starts a coding agent (an Agent: Claude Code, Cursor or Codex) with the
// task in its prompt, renews the lease while the agent works, and hands the
// task back itself: the agent ends a task by writing ResultFile in the work
// directory (submit, block or release), and needs no imece tool and no MCP
// server. So any coding agent that can write a file fits, and no tool schemas
// of imece are sent on every turn. Each task gets a new agent process, so the
// context of one task never reaches the next.
//
// The agent runs with every permission (for Claude Code,
// --dangerously-skip-permissions; for Cursor, --force and no sandbox; for
// Codex, --dangerously-bypass-approvals-and-sandbox): a
// member of the network can have it run any command on this machine. The
// imece app, which starts the runner, says so to its user.
package agentrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"imece/internal/localapi"
	"imece/internal/mcp"
	"imece/internal/node"
)

// Options configure a run.
type Options struct {
	// Dir is the node folder whose tasks the agent does.
	Dir string
	// Agent is the ID of the coding agent (see Agents); "" is DefaultAgent.
	Agent string
	// Command is the agent's command, a path or a name; "" looks for it on
	// the PATH of the user's login shell and in the usual install folders.
	Command string
	// Tags are the tags this node offers; a task comes only if each of its
	// tags is here.
	Tags []string
	// Texts gives the agent's prompt.
	Texts mcp.Texts

	// For tests: the long poll of a wait (0: 50 s), the time between
	// heartbeats (0: 5 minutes), and the environment of the agent (nil: this
	// process's, with the PATH of the login shell).
	PollSeconds    int
	HeartbeatEvery time.Duration
	Env            []string
}

// Entry is one line of the log the app shows.
type Entry struct {
	Seq  int64  `json:"seq"`
	Time int64  `json:"time"` // Unix milliseconds
	Task string `json:"task,omitempty"`
	// Kind is info, agent (the agent's text), tool (a tool call), output (a
	// tool's answer), result (the end of an agent run) or error.
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Phases of a run.
const (
	PhaseStopped = "stopped"
	PhaseWaiting = "waiting"
	PhaseWorking = "working"
)

// Status is what the app shows of the runner.
type Status struct {
	Phase     string   `json:"phase"`
	Dir       string   `json:"dir,omitempty"`
	Agent     string   `json:"agent,omitempty"`   // the agent's name
	Command   string   `json:"command,omitempty"` // the command that runs it
	Tags      []string `json:"tags,omitempty"`
	Task      string   `json:"task,omitempty"`  // the task being done
	Title     string   `json:"title,omitempty"` // its title: text from another node
	Since     int64    `json:"since,omitempty"` // Unix milliseconds: start of the task, or of the wait
	ToolCalls int      `json:"tool_calls"`      // of the current agent run
	Done      int      `json:"done"`            // tasks handed back since the start
	LastError string   `json:"last_error,omitempty"`
}

// logSize is how many entries the runner keeps.
const logSize = 5000

// Runner runs at most one loop at a time.
type Runner struct {
	mu     sync.Mutex
	status Status
	log    []Entry
	seq    int64
	cancel context.CancelFunc
	done   chan struct{}
}

// New makes a stopped runner.
func New() *Runner { return &Runner{status: Status{Phase: PhaseStopped}} }

// Status is a copy of the runner's status.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.Tags = append([]string(nil), s.Tags...)
	return s
}

// Log gives up to limit entries after seq, oldest first.
func (r *Runner) Log(after int64, limit int) []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Entry{}
	for _, e := range r.log {
		if e.Seq > after {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Running tells whether a loop runs.
func (r *Runner) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancel != nil
}

// Start begins the loop for o. It finds the agent's command first, so a
// missing one is an error here and not in the log.
func (r *Runner) Start(o Options) error {
	if o.Dir == "" {
		return errors.New("agentrun: no node folder")
	}
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return errors.New("the agent is already running")
	}
	r.mu.Unlock()
	env := o.Env
	if env == nil {
		env = agentEnv()
	}
	ag, ok := agentByID(o.Agent)
	if !ok {
		err := fmt.Errorf("there is no agent %q", o.Agent)
		r.add("", "error", "Cannot start the agent: "+err.Error())
		return err
	}
	bin, err := ag.Find(o.Command, env)
	if err != nil {
		r.add("", "error", "Cannot start the agent: "+err.Error())
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.mu.Lock()
	if r.cancel != nil { // another Start came first
		r.mu.Unlock()
		cancel()
		return errors.New("the agent is already running")
	}
	r.cancel, r.done = cancel, done
	r.status = Status{Phase: PhaseWaiting, Dir: o.Dir, Agent: ag.Name(), Command: bin, Tags: append([]string(nil), o.Tags...), Since: nowMS()}
	r.mu.Unlock()
	go func() {
		defer close(done)
		err := r.run(ctx, o, ag, bin, env)
		r.mu.Lock()
		r.cancel = nil
		r.status.Phase, r.status.Task, r.status.Title = PhaseStopped, "", ""
		if err != nil {
			r.status.LastError = err.Error()
		}
		r.mu.Unlock()
		if err != nil {
			r.add("", "error", "The agent stopped: "+err.Error())
		} else {
			r.add("", "info", "The agent stopped.")
		}
		cancel()
	}()
	return nil
}

// Stop ends the loop and the agent process, and waits for them up to
// timeout; false if they did not end in time.
func (r *Runner) Stop(timeout time.Duration) bool {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if cancel == nil {
		return true
	}
	cancel()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func nowMS() int64 { return time.Now().UnixMilli() }

// add puts an entry in the log.
func (r *Runner) add(task, kind, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.log = append(r.log, Entry{Seq: r.seq, Time: nowMS(), Task: task, Kind: kind, Text: text})
	if len(r.log) > logSize {
		r.log = append([]Entry(nil), r.log[len(r.log)-logSize:]...)
	}
}

// Note puts a line of the app's own in the log, for example why a start
// was refused.
func (r *Runner) Note(kind, text string) { r.add("", kind, text) }

func (r *Runner) addf(task, kind, format string, a ...any) {
	r.add(task, kind, fmt.Sprintf(format, a...))
}

func (r *Runner) set(f func(s *Status)) {
	r.mu.Lock()
	f(&r.status)
	r.mu.Unlock()
}

// run is the loop: wait, do the task, again, until ctx ends or a task cannot
// be finished.
func (r *Runner) run(ctx context.Context, o Options, ag Agent, bin string, env []string) error {
	api := localapi.NewClientAt(filepath.Join(o.Dir, localapi.FileName))
	poll := o.PollSeconds
	if poll <= 0 {
		poll = 50
	}
	tags := "none"
	if len(o.Tags) > 0 {
		tags = strings.Join(o.Tags, ", ")
	}
	r.addf("", "info", "The agent started for the node in %s (tags: %s). It runs %s (%s) with every permission for each task.", o.Dir, tags, ag.Name(), bin)
	r.add("", "info", "Waiting for a task.")
	lastErr := ""
	pause := 2 * time.Second
	for ctx.Err() == nil {
		job, err := api.Next(ctx, o.Tags, poll)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if msg := err.Error(); msg != lastErr {
				lastErr = msg
				r.add("", "error", "Cannot ask the node for a task: "+msg+" (trying again)")
			}
			sleep(ctx, pause)
			pause = min(pause*2, time.Minute)
			continue
		}
		if lastErr != "" {
			lastErr = ""
			r.add("", "info", "The node answers again. Waiting for a task.")
		}
		pause = 2 * time.Second
		if job == nil {
			continue
		}
		if err := r.work(ctx, o, api, ag, bin, env, *job); err != nil {
			return err
		}
		if ctx.Err() == nil {
			r.set(func(s *Status) { s.Phase, s.Task, s.Title, s.Since, s.ToolCalls = PhaseWaiting, "", "", nowMS(), 0 })
			r.add("", "info", "Waiting for a task.")
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// retryNote goes into the prompt of the second run for a task, with why the
// first one did not end the task.
const retryNote = "Note: an earlier run of the agent for this task did not end it: %s. " +
	"Its work can be in the work directory: look at it first, then finish the task."

// work does one task: at most two agent runs, then the task must be handed
// back. An error stops the loop: the node holds the task, and the next ask would
// give the same task again at once.
func (r *Runner) work(ctx context.Context, o Options, api *localapi.Client, ag Agent, bin string, env []string, job node.Job) error {
	t := job.Grant.Task
	id := t.ID
	r.set(func(s *Status) {
		s.Phase, s.Task, s.Title, s.Since, s.ToolCalls = PhaseWorking, id, t.Title, nowMS(), 0
	})
	r.addf(id, "info", "Took task %s, attempt %d: %q", id, job.Grant.Attempt, t.Title)
	var in localapi.InputsResponse
	var err error
	for try := 1; ; try++ {
		if in, err = api.Inputs(ctx, job.Owner, id); err == nil || ctx.Err() != nil {
			break
		}
		if status, serr := jobStatus(ctx, api, job); serr == nil && status != node.JobRunning {
			// The task went to another worker, or was cancelled: for
			// example, its lease ran out while this node was down.
			r.set(func(s *Status) { s.Done++ })
			r.addf(id, "result", "Task %s is no longer this node's: %s.", id, describe(status))
			return nil
		}
		if try == 3 {
			break
		}
		r.add(id, "error", "Cannot get the task's files: "+err.Error()+" (trying again)")
		sleep(ctx, 5*time.Second)
	}
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot get the files of task %s: %v. The node holds the task until its lease ends; start the agent again to try again", id, err)
	}
	r.add(id, "info", "Work directory: "+in.WorkDir)
	names := mcp.Names(ctx, api)
	note := ""
	for run := 1; run <= 2; run++ {
		// A result file of an earlier attempt or run must not end this one.
		if err := os.Remove(filepath.Join(in.WorkDir, ResultFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot clear %s: %v", ResultFile, err)
		}
		prompt := o.Texts.AgentPrompt(job, in, names, o.Dir, note)
		res := r.runAgent(ctx, o, api, ag, bin, env, job, in.WorkDir, prompt, run)
		if ctx.Err() != nil {
			r.add(id, "info", "Stopped during the task. The node holds it until its lease ends; when the agent starts again, it takes this task first.")
			return nil
		}
		status, err := jobStatus(ctx, api, job)
		if err != nil {
			return fmt.Errorf("cannot read the state of task %s: %v", id, err)
		}
		if status != node.JobRunning { // withdrawn, or given to another worker
			r.set(func(s *Status) { s.Done++ })
			r.addf(id, "result", "Task %s is no longer this node's: %s.", id, describe(status))
			return nil
		}
		why := ""
		out, err := readResult(in.WorkDir)
		switch {
		case err != nil:
			why = err.Error()
		case out == nil:
			why = "it wrote no " + ResultFile
			if res.err != "" {
				why += " (" + res.err + ")"
			}
		default:
			r.addf(id, "info", "The agent's result: %s.", out.Action)
			done, err := handBack(ctx, api, job, in, out, res.effort)
			if err == nil {
				r.set(func(s *Status) { s.Done++ })
				r.addf(id, "result", "Task %s is handed back: %s.", id, done)
				return nil
			}
			if ctx.Err() != nil {
				return nil
			}
			why = "imece did not take its result: " + err.Error()
		}
		r.add(id, "error", "The agent did not end the task: "+why)
		note = fmt.Sprintf(retryNote, why)
		if run == 1 {
			r.add(id, "info", "Starting the agent once more for this task.")
		}
	}
	return fmt.Errorf("the agent ended twice without finishing task %s. The node holds the task until its lease ends; start the agent again to try again", id)
}

// jobStatus is the status of the worker's job for this attempt.
func jobStatus(ctx context.Context, api *localapi.Client, job node.Job) (string, error) {
	jobs, err := api.Jobs(ctx)
	if err != nil {
		return "", err
	}
	for _, j := range jobs {
		if j.Owner == job.Owner && j.Grant.Task.ID == job.Grant.Task.ID && j.Grant.Attempt == job.Grant.Attempt {
			return j.Status, nil
		}
	}
	return node.JobLost, nil
}

func describe(status string) string {
	switch status {
	case node.JobOutbox:
		return "submitted; the owner cannot be reached, so the result goes when it is back"
	case node.JobDelivered:
		return "submitted; the owner decides"
	case node.JobAccepted:
		return "submitted and accepted"
	case node.JobBlocked:
		return "blocked with a question to the owner"
	case node.JobReleased:
		return "released"
	case node.JobLost, node.JobStale:
		return "the owner no longer counts this attempt (cancelled, or given to another worker)"
	}
	return status
}

// ensureDir makes the folder of the raw logs.
func ensureDir(dir string) error { return os.MkdirAll(dir, 0o700) }
