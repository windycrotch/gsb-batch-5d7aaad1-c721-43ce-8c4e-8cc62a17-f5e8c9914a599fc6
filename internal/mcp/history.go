package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"imece/internal/identity"
	"imece/internal/node"
)

// historyPages bounds how many pages of events history reads.
const historyPages = 50

// queueKinds are the events the queue writes for a task it gives out.
var queueKinds = map[string]bool{"posted": true, "claimed": true, "expired": true, "released": true, "blocked": true,
	"submitted": true, "stale": true, "accepted": true, "rejected": true, "reopened": true, "cancelled": true, "adopted": true}

// history reads the queue's events of the given tasks (all tasks if ids is
// empty), oldest first, best effort: a failure gives what was read so far.
func (s *Server) history(ctx context.Context, ids ...string) map[string][]node.Event {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	out := map[string][]node.Event{}
	var after int64
	for range historyPages {
		evs, err := s.api.Events(ctx, after, 1000)
		if err != nil || len(evs) == 0 {
			break
		}
		for _, e := range evs {
			if queueKinds[e.Kind] && e.Task != "" && (len(want) == 0 || want[e.Task]) {
				out[e.Task] = append(out[e.Task], e)
			}
		}
		after = evs[len(evs)-1].ID
		if len(evs) < 1000 {
			break
		}
	}
	return out
}

// dropped says why an attempt ended without an accepted result; "" for an
// event that ends no attempt.
func dropped(e node.Event) string {
	switch e.Kind {
	case "expired":
		return "lease ran out"
	case "released":
		return "released by the worker"
	case "rejected":
		return "rejected"
	case "blocked":
		return "blocked with a question"
	}
	return ""
}

// dropSummary counts why the earlier attempts of a task ended, for example
// "1 lease ran out, 1 rejected".
func dropSummary(evs []node.Event) string {
	n := map[string]int{}
	for _, e := range evs {
		if why := dropped(e); why != "" {
			n[why]++
		}
	}
	parts := make([]string, 0, len(n))
	for why, c := range n {
		parts = append(parts, fmt.Sprintf("%d %s", c, why))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// renderHistory lists a task's events, one per line. Text a worker wrote
// (a question, a summary) is left out: imece_tasks shows the current one fenced.
func renderHistory(evs []node.Event, names nameBook) string {
	if len(evs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("History:\n")
	for _, e := range evs {
		who := names.who(identity.PublicKey(e.Peer))
		var line string
		switch e.Kind {
		case "posted":
			line = "posted"
		case "claimed":
			line = e.Detail + " taken by " + who
		case "expired":
			line = "the lease of " + who + " ran out (no heartbeat in time); the task was open again"
		case "released":
			line = who + " released the task unfinished"
		case "blocked":
			line = who + " handed the task back with a question"
		case "submitted":
			line = who + " submitted a result"
		case "stale":
			line = "a late result came from " + who + " (" + e.Detail + "); it is kept as a stale result"
		case "accepted":
			line = "accepted"
		case "rejected":
			line = "rejected, reason: " + e.Detail
		case "reopened":
			line = "reopened"
		case "cancelled":
			line = "cancelled"
		case "adopted":
			line = "a stale result of " + who + " was taken as the result (" + e.Detail + ")"
		default:
			line = e.Kind
		}
		fmt.Fprintf(&b, "  %s  %s\n", when(e.At), line)
	}
	return b.String()
}
