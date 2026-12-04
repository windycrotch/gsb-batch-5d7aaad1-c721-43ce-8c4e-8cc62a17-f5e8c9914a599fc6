package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
)

func (s *Server) status(ctx context.Context, _ struct{}) (string, error) {
	st, err := s.api.Status(ctx)
	if err != nil {
		return "", err
	}
	return renderStatus(st), nil
}

func (s *Server) peers(ctx context.Context, _ struct{}) (string, error) {
	ps, err := s.api.Peers(ctx)
	if err != nil {
		return "", err
	}
	return renderPeers(ps), nil
}

type postArgs struct {
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Body          string             `json:"body"`
	Tags          []string           `json:"tags"`
	Priority      int                `json:"priority"`
	After         []string           `json:"after"`
	Inputs        []proto.BlobRef    `json:"inputs"`
	Scope         string             `json:"scope"`
	Size          int                `json:"size"`
	AllowSubtasks bool               `json:"allow_subtasks"`
	Files         []localapi.FileArg `json:"files"`
	Repo          *localapi.RepoArg  `json:"repo"`
	Report        bool               `json:"report"`
}

func (a postArgs) task() localapi.NewTask {
	return localapi.NewTask{
		TaskSpec: proto.TaskSpec{ID: a.ID, Title: a.Title, Body: a.Body, Tags: a.Tags, Inputs: a.Inputs,
			Scope: a.Scope, Size: a.Size, AllowSubtasks: a.AllowSubtasks},
		Deps: a.After, Priority: a.Priority,
	}
}

func (s *Server) post(ctx context.Context, a postArgs) (string, error) {
	t, err := s.api.PostWith(ctx, localapi.PostRequest{NewTask: a.task(), Files: a.Files, Repo: a.Repo, Report: a.Report})
	if err != nil {
		return "", err
	}
	text := fmt.Sprintf("Posted task %s (%q) with %d input file(s). It is open; call imece_results later to see what came back.", t.ID, t.Title, len(t.Inputs))
	if c := baseOf(t.Body); c != "" {
		text += fmt.Sprintf(" Base commit: %s.", short(c))
		if t.Scope == proto.ScopeSnapshot && !strings.Contains(t.Body, localapi.RemoteLabel) {
			text += " " + snapshotNote
		}
	}
	return text, nil
}

// snapshotNote tells the owner why the worker names another base commit.
const snapshotNote = "A snapshot base is a copy of your commit with a new hash: the worker sees and reports this hash, " +
	"not the hash of your commit. imece_fetch rebuilds the worker's commits on your commit."

// baseOf reads the base commit from the base line of a task's text.
func baseOf(body string) string {
	for _, line := range strings.Split(body, "\n") {
		if c, ok := strings.CutPrefix(strings.TrimSpace(line), strings.TrimSpace(localapi.BaseLabel)); ok {
			return strings.TrimSpace(c)
		}
	}
	return ""
}

func short(commit string) string { return commit[:min(len(commit), 12)] }

// maxPostMany is the most cards imece_post_many takes in one call.
const maxPostMany = 50

type postManyCard struct {
	Key string `json:"key"`
	postArgs
}

type postManyArgs struct {
	Cards []postManyCard `json:"cards"`
}

// postMany gives out a set of cards in one call. Cards name each other by key
// in after, so the caller needs no task ID; an entry of after that is no key
// of this call is taken as the ID of a task already in the queue. The cards
// are posted in an order that puts a card after the ones it needs. If one
// fails, the cards already posted are cancelled and nothing stays open.
func (s *Server) postMany(ctx context.Context, a postManyArgs) (string, error) {
	n := len(a.Cards)
	if n == 0 || n > maxPostMany {
		return "", fmt.Errorf("imece_post_many takes 1 to %d cards, got %d", maxPostMany, n)
	}
	index := map[string]int{}
	for i, c := range a.Cards {
		switch {
		case c.Key == "":
			return "", fmt.Errorf("card %d has no key", i+1)
		case c.Title == "":
			return "", fmt.Errorf("card %q has no title", c.Key)
		}
		if _, dup := index[c.Key]; dup {
			return "", fmt.Errorf("the key %q is used by two cards", c.Key)
		}
		index[c.Key] = i
	}
	// Order the cards: a card follows the cards of this call that it needs.
	order := make([]int, 0, n)
	done := make([]bool, n)
	for len(order) < n {
		moved := false
		for i, c := range a.Cards {
			if done[i] {
				continue
			}
			ready := true
			for _, dep := range c.After {
				if j, ok := index[dep]; ok && !done[j] {
					ready = false
					break
				}
			}
			if ready {
				done[i], moved = true, true
				order = append(order, i)
			}
		}
		if !moved {
			var stuck []string
			for i, c := range a.Cards {
				if !done[i] {
					stuck = append(stuck, c.Key)
				}
			}
			return "", fmt.Errorf("the cards wait for each other in a circle: %s", strings.Join(stuck, ", "))
		}
	}
	ids := map[string]string{}
	var posted []string
	var lines []string
	snapshot := false
	for _, i := range order {
		c := a.Cards[i]
		after := make([]string, len(c.After))
		for k, dep := range c.After {
			if id, ok := ids[dep]; ok {
				after[k] = id
			} else {
				after[k] = dep
			}
		}
		c.After = after
		t, err := s.api.PostWith(ctx, localapi.PostRequest{NewTask: c.task(), Files: c.Files, Repo: c.Repo, Report: c.Report})
		if err != nil {
			var undone []string
			for _, id := range posted {
				if s.api.Cancel(ctx, id) == nil {
					undone = append(undone, id)
				}
			}
			return "", fmt.Errorf("card %q was not posted: %w. The %d card(s) posted before it are cancelled (%s)",
				c.Key, err, len(posted), strings.Join(undone, ", "))
		}
		ids[c.Key] = t.ID
		posted = append(posted, t.ID)
		deps := ""
		if len(after) > 0 {
			deps = ", after " + strings.Join(after, ", ")
		}
		if c := baseOf(t.Body); c != "" {
			deps += ", base " + short(c)
			if t.Scope == proto.ScopeSnapshot && !strings.Contains(t.Body, localapi.RemoteLabel) {
				snapshot = true
			}
		}
		lines = append(lines, fmt.Sprintf("  %s -> task %s (%q%s)", c.Key, t.ID, t.Title, deps))
	}
	text := fmt.Sprintf("Posted %d task(s):\n%s\nThey are open. A card with after waits until the cards it names are accepted. Call imece_results to see what comes back.",
		len(posted), strings.Join(lines, "\n"))
	if snapshot {
		text += " " + snapshotNote
	}
	return text, nil
}

type tasksArgs struct {
	Status string `json:"status"`
	ID     string `json:"id"`
}

func (s *Server) tasks(ctx context.Context, a tasksArgs) (string, error) {
	names := s.names(ctx)
	if a.ID != "" {
		t, err := s.api.Task(ctx, a.ID)
		if err != nil {
			return "", err
		}
		return renderTaskDetail(t, names) + renderHistory(s.history(ctx, a.ID)[a.ID], names), nil
	}
	var filter []string
	if a.Status != "" {
		filter = strings.Split(a.Status, ",")
	}
	ts, err := s.api.Tasks(ctx, filter...)
	if err != nil {
		return "", err
	}
	var hist map[string][]node.Event
	for _, t := range ts {
		if t.Attempt > 1 {
			hist = s.history(ctx)
			break
		}
	}
	return renderTasks(ts, names, hist), nil
}

type reopenArgs struct {
	ID   string  `json:"id"`
	Body *string `json:"body"`
}

func (s *Server) reopen(ctx context.Context, a reopenArgs) (string, error) {
	if err := s.api.Reopen(ctx, a.ID, a.Body); err != nil {
		return "", err
	}
	return "Task " + a.ID + " is open again.", nil
}

type idArgs struct {
	ID string `json:"id"`
}

func (s *Server) cancel(ctx context.Context, a idArgs) (string, error) {
	if err := s.api.Cancel(ctx, a.ID); err != nil {
		return "", err
	}
	return "Task " + a.ID + " is cancelled.", nil
}

type resultsArgs struct {
	WaitSeconds int  `json:"wait_seconds"`
	All         bool `json:"all"`
}

// resultsPoll is how often a waiting imece_results looks again.
var resultsPoll = time.Second

// results lists what waits for the owner: submitted results, stale ones and
// blocked tasks with their questions. With wait_seconds it holds the call
// until one of those appears. An item given
// in full by an earlier call is not given again (unless all is set): it is
// named in one line, and it does not end a wait.
func (s *Server) results(ctx context.Context, a resultsArgs) (string, error) {
	wait := time.Duration(min(max(a.WaitSeconds, 0), 50)) * time.Second
	deadline := time.Now().Add(wait)
	for {
		checked := time.Now().Unix()
		waiting, err := s.api.Tasks(ctx, queue.Submitted, queue.Blocked, queue.Open)
		if err != nil {
			return "", err
		}
		waiting = slices.DeleteFunc(waiting, func(t queue.Task) bool { return t.Status == queue.Open && len(t.Releases) == 0 })
		stale, err := s.api.Stale(ctx, "")
		if err != nil {
			return "", err
		}
		fresh, old := s.splitShown(waiting, stale, a.All)
		if fresh.any() || !time.Now().Before(deadline) {
			pending, err := s.api.Tasks(ctx, queue.Open, queue.Running)
			if err != nil {
				return "", err
			}
			s.markShown(fresh)
			text := renderResults(fresh, old, pending, s.names(ctx))
			if len(pending) > 0 && s.waitCmd != "" {
				text += fmt.Sprintf("\nTo wait with no call, run this shell command in the background; it ends when something new comes, then call imece_results: %s --since %d", s.waitCmd, checked)
			}
			return text, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(min(resultsPoll, time.Until(deadline))):
		}
	}
}

// waitingItems is what waits for the owner's decision.
type waitingItems struct {
	tasks []queue.Task
	stale []queue.StaleResult
}

func (w waitingItems) any() bool { return len(w.tasks)+len(w.stale) > 0 }

// A task's key changes when it changes state or gets a new result; a stale
// result never changes.
func taskKey(t queue.Task) string {
	if t.Status == queue.Open && len(t.Releases) > 0 {
		// An open card is shown for its releases only: a reject or an
		// expired lease does not make it new again.
		last := t.Releases[len(t.Releases)-1]
		return fmt.Sprintf("r/%s/%d/%d", t.ID, len(t.Releases), last.At)
	}
	return fmt.Sprintf("t/%s/%s/%d/%d", t.ID, t.Status, t.Attempt, t.UpdatedAt)
}

func staleKey(st queue.StaleResult) string { return fmt.Sprintf("s/%d", st.ID) }

// splitShown parts the waiting items into those not given in full yet and
// those already given; with all, every item counts as not given yet.
func (s *Server) splitShown(tasks []queue.Task, stale []queue.StaleResult, all bool) (fresh, old waitingItems) {
	s.shownMu.Lock()
	defer s.shownMu.Unlock()
	for _, t := range tasks {
		if all || !s.shown[taskKey(t)] {
			fresh.tasks = append(fresh.tasks, t)
		} else {
			old.tasks = append(old.tasks, t)
		}
	}
	for _, st := range stale {
		if all || !s.shown[staleKey(st)] {
			fresh.stale = append(fresh.stale, st)
		} else {
			old.stale = append(old.stale, st)
		}
	}
	return fresh, old
}

func (s *Server) markShown(w waitingItems) {
	s.shownMu.Lock()
	defer s.shownMu.Unlock()
	for _, t := range w.tasks {
		s.shown[taskKey(t)] = true
	}
	for _, st := range w.stale {
		s.shown[staleKey(st)] = true
	}
}

type acceptArgs struct {
	ID      string `json:"id"`
	StaleID int64  `json:"stale_id"`
}

func (s *Server) accept(ctx context.Context, a acceptArgs) (string, error) {
	id := a.ID
	switch {
	case (a.ID == "") == (a.StaleID == 0):
		return "", errors.New("pass exactly one of id and stale_id")
	case a.StaleID != 0:
		stale, err := s.api.Stale(ctx, "")
		if err != nil {
			return "", err
		}
		for _, st := range stale {
			if st.ID == a.StaleID {
				id = st.TaskID
			}
		}
		if id == "" {
			return "", fmt.Errorf("no stale result %d", a.StaleID)
		}
		if err := s.api.Adopt(ctx, a.StaleID); err != nil {
			return "", err
		}
	}
	if _, err := s.api.Accept(ctx, id); err != nil {
		return "", err
	}
	return "Accepted task " + id + ". The signed receipt is stored on both nodes.", nil
}

type rejectArgs struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func (s *Server) reject(ctx context.Context, a rejectArgs) (string, error) {
	if err := s.api.Reject(ctx, a.ID, a.Reason); err != nil {
		return "", err
	}
	return "Rejected task " + a.ID + "; it is open again with your feedback.", nil
}

type outputsArgs struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
}

func (s *Server) outputs(ctx context.Context, a outputsArgs) (string, error) {
	files, err := s.api.Export(ctx, a.ID, a.Dir)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "The result of task " + a.ID + " has no files.", nil
	}
	return fmt.Sprintf("Wrote %d file(s) of task %s (from another node: check them before use):\n%s", len(files), a.ID, strings.Join(files, "\n")), nil
}

type fetchArgs struct {
	ID   string `json:"id"`
	Repo string `json:"repo"`
}

func (s *Server) fetch(ctx context.Context, a fetchArgs) (string, error) {
	got, err := s.api.Fetch(ctx, a.ID, a.Repo)
	if err != nil {
		return "", err
	}
	ref := got.Ref
	text := fmt.Sprintf("Fetched the result of task %s into %s of %s. Your checked-out branch is unchanged: review it "+
		"(for example git log, git diff HEAD...%s) and merge it yourself.", a.ID, ref, a.Repo, ref)
	if got.Replayed {
		text += " The task's base was a snapshot: a copy of your commit with a new hash, which is the base the worker saw " +
			"and reports. The worker's commits were rebuilt on your commit, so their hashes differ from the hashes in the " +
			"worker's summary; the commits as they came are in " + got.Original + "."
	}
	if got.Note != "" {
		text += " Note: " + got.Note
	}
	return text, nil
}
