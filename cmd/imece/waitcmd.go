package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"imece/internal/localapi"
	"imece/internal/queue"
)

// waitPoll is how often imece wait looks at the queue.
var waitPoll = 2 * time.Second

// news is one thing that came for the owner's decision.
type news struct {
	Task    string `json:"task"`
	Kind    string `json:"kind"` // submitted, blocked, released, stale
	Title   string `json:"title,omitempty"`
	At      int64  `json:"at"`
	StaleID int64  `json:"stale_id,omitempty"`
	Reason  string `json:"reason,omitempty"` // the last release's reason
}

// waitResult is what imece wait gives: the news, or why it ended without.
type waitResult struct {
	News    []news `json:"news"`
	Ended   string `json:"ended,omitempty"` // "timeout" or "idle" when there is no news
	Checked int64  `json:"checked"`         // the time of the last look, for the next --since
}

// newsSince picks what changed at since or later and waits for the owner: a
// submitted result, a blocked task, a release (the card is open again), a
// stale result. The same second counts, so nothing between two looks is lost.
func newsSince(tasks []queue.Task, stale []queue.StaleResult, since int64) []news {
	var out []news
	for _, t := range tasks {
		switch {
		case (t.Status == queue.Submitted || t.Status == queue.Blocked) && t.UpdatedAt >= since:
			out = append(out, news{Task: t.ID, Kind: t.Status, Title: t.Title, At: t.UpdatedAt})
		case t.Status == queue.Open && len(t.Releases) > 0:
			last := t.Releases[len(t.Releases)-1]
			if last.At >= since {
				out = append(out, news{Task: t.ID, Kind: "released", Title: t.Title, At: last.At, Reason: last.Reason})
			}
		}
	}
	for _, st := range stale {
		if st.At >= since {
			out = append(out, news{Task: st.TaskID, Kind: "stale", At: st.At, StaleID: st.ID})
		}
	}
	return out
}

func cmdWait(ctx context.Context, e env, args []string) error {
	var since int64
	var timeout time.Duration
	return remote(ctx, e, "wait", args, [2]int{0, 0}, func(c *cli) {
		c.Int64Var(&since, "since", 0, "unix time: news from then on (default: now); imece_results gives the time of its look")
		c.DurationVar(&timeout, "timeout", time.Hour, "give up after this long; 0 for no limit")
	}, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		if since <= 0 {
			since = time.Now().Unix()
		}
		res, err := waitForNews(ctx, api, since, timeout)
		return res, func(e env) { printWait(e, res) }, err
	})
}

// waitForNews looks at the queue until news comes, no task is open or
// running (nothing more can come), or the timeout ends.
func waitForNews(ctx context.Context, api *localapi.Client, since int64, timeout time.Duration) (waitResult, error) {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		checked := time.Now().Unix()
		tasks, err := api.Tasks(ctx, queue.Submitted, queue.Blocked, queue.Open, queue.Running)
		if err != nil {
			return waitResult{}, err
		}
		stale, err := api.Stale(ctx, "")
		if err != nil {
			return waitResult{}, err
		}
		res := waitResult{News: newsSince(tasks, stale, since), Checked: checked}
		if len(res.News) > 0 {
			return res, nil
		}
		out := false
		for _, t := range tasks {
			out = out || t.Status == queue.Open || t.Status == queue.Running
		}
		if !out {
			res.Ended = "idle"
			return res, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			res.Ended = "timeout"
			return res, nil
		}
		select {
		case <-ctx.Done():
			return waitResult{}, ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}

func printWait(e env, r waitResult) {
	switch r.Ended {
	case "idle":
		fmt.Fprintln(e.stdout, "No task is open or running: nothing more can come.")
	case "timeout":
		fmt.Fprintf(e.stdout, "Nothing new. To wait again, run the same command with --since %d\n", r.Checked)
	}
	for _, n := range r.News {
		line := fmt.Sprintf("%s  %-9s %s", n.Task, n.Kind, n.Title)
		if n.Kind == "stale" {
			line = fmt.Sprintf("%s  stale     stale_id %d", n.Task, n.StaleID)
		}
		if n.Reason != "" {
			// The reason is a worker's text: one short line, as data.
			reason := strings.Join(strings.Fields(n.Reason), " ")
			if len(reason) > 160 {
				reason = reason[:160] + "..."
			}
			line += "\n    reason (from the worker): " + reason
		}
		fmt.Fprintln(e.stdout, line)
	}
	if len(r.News) > 0 {
		fmt.Fprintln(e.stdout, "Call imece_results (or imece tasks <id>) to see them in full and decide.")
	}
}
