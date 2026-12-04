package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"imece/internal/identity"
	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
)

type flagT = flag.Flag

func readAll(r io.Reader) ([]byte, error) { return io.ReadAll(r) }

func at(unix int64) string {
	if unix == 0 {
		return "-"
	}
	return time.Unix(unix, 0).Local().Format("2006-01-02 15:04")
}

func printStatus(e env, st localapi.Status) {
	fmt.Fprintf(e.stdout, "%s\nkey          %s\nfingerprint  %s\nnetwork      %s\nmembers      %d known, %d connected directly\ntasks        %s\njobs         %s\n",
		st.Name, st.Key, st.Fingerprint, st.Network, st.Counts.Peers, st.Connected,
		countText(st.Counts.Tasks), countText(st.Counts.Jobs))
}

func countText(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func printPeers(e env, ps []node.Peer) {
	if len(ps) == 0 {
		fmt.Fprintln(e.stdout, "no peers known yet")
	}
	for _, p := range ps {
		state := map[string]string{node.ConnDirect: "direct", node.ConnRelayed: "relayed, no direct path yet"}[p.Conn]
		if state == "" {
			state = "not connected"
		}
		name := p.Name
		if name == "" {
			name = p.NodeKey.Short()
		}
		fmt.Fprintf(e.stdout, "%-16s %s  %s  seen %s\n", name, p.NodeKey, state, at(p.LastSeen))
		if p.LastError != "" {
			fmt.Fprintf(e.stdout, "                 last error: %s\n", p.LastError)
		}
	}
}

func printTasks(e env, ts []queue.Task) {
	if len(ts) == 0 {
		fmt.Fprintln(e.stdout, "no tasks")
	}
	for _, t := range ts {
		held := ""
		if t.ClaimedBy != "" {
			held = "  held by " + t.ClaimedBy.Short()
		}
		fmt.Fprintf(e.stdout, "%-14s %-9s %s%s\n", t.ID, t.Status, t.Title, held)
	}
}

func printTask(e env, t queue.Task) {
	fmt.Fprintf(e.stdout, "%s  %s  (attempt %d)\n%s\n", t.ID, t.Status, t.Attempt, t.Title)
	if t.Body != "" {
		fmt.Fprintf(e.stdout, "\n%s\n", t.Body)
	}
	for _, f := range [][2]string{{"note", t.Note}, {"question", t.Question}, {"feedback", t.Feedback}} {
		if f[1] != "" {
			fmt.Fprintf(e.stdout, "%s: %s\n", f[0], f[1])
		}
	}
	if t.Submission != nil {
		printSubmission(e, *t.Submission)
	}
}

func printSubmission(e env, env identity.Envelope) {
	var s proto.Submission
	if err := env.Open(proto.TypeSubmission, &s); err != nil {
		fmt.Fprintf(e.stdout, "result: does not verify (%v)\n", err)
		return
	}
	fmt.Fprintf(e.stdout, "result by %s (attempt %d, %s):\n%s\n", s.WorkerKey.Short(), s.Attempt, at(s.SubmittedAt), s.Summary)
	for _, o := range s.Outputs {
		fmt.Fprintf(e.stdout, "  output %s (%d bytes, sha256 %s)\n", o.Name, o.Size, o.SHA256)
	}
}

func printStale(e env, rs []queue.StaleResult) {
	if len(rs) == 0 {
		fmt.Fprintln(e.stdout, "no stale results")
	}
	for _, r := range rs {
		fmt.Fprintf(e.stdout, "stale %d  task %s  attempt %d  worker %s\n", r.ID, r.TaskID, r.Attempt, r.Worker.Short())
		printSubmission(e, r.Submission)
	}
}

func printJobs(e env, js []node.Job) {
	if len(js) == 0 {
		fmt.Fprintln(e.stdout, "no jobs")
	}
	for _, j := range js {
		fmt.Fprintf(e.stdout, "%-14s %-9s %s  owner %s\n", j.Grant.Task.ID, j.Status, j.Grant.Task.Title, j.Owner.Short())
		if j.Feedback != "" {
			fmt.Fprintf(e.stdout, "               %s\n", j.Feedback)
		}
	}
}

func printReceipts(e env, rs []node.ReceiptRow) {
	if len(rs) == 0 {
		fmt.Fprintln(e.stdout, "no receipts")
	}
	for _, r := range rs {
		fmt.Fprintf(e.stdout, "%s  task %s  owner %s  worker %s\n", at(r.At), r.TaskID, r.Owner.Short(), r.Worker.Short())
	}
}
