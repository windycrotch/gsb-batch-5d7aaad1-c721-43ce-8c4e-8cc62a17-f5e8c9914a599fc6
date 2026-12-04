package mcp

import (
	"context"
	"encoding/json"
	"fmt"
)

// tool is one MCP tool: its listing and the function that runs it.
type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	run         func(ctx context.Context, args json.RawMessage) (string, error)
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 0, "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func strs(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

// files describes a list of file references, passed through as given.
func files(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": map[string]any{
		"type": "object", "required": []string{"name", "sha256", "size"},
		"properties": map[string]any{"name": str("file name"), "sha256": str("hex SHA-256"), "size": integer("bytes")},
	}}
}

// fileArgs describes a list of local files, given by path.
func fileArgs(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": obj(map[string]any{
		"path": str("Path of a local file."),
		"name": str("Name the file gets for the other node: a relative path with / separators. Default: the file's base name."),
	}, "path")}
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func decode(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("bad arguments: %w", err)
	}
	return nil
}

// typed wraps a handler that takes decoded arguments.
func typed[A any](f func(ctx context.Context, a A) (string, error)) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var a A
		if err := decode(raw, &a); err != nil {
			return "", err
		}
		return f(ctx, a)
	}
}

var (
	readOnly = map[string]any{"readOnlyHint": true}
)

func newTaskProps() map[string]any {
	return map[string]any{
		"title":          str("Short title (required)."),
		"body":           str("What to do, with everything the worker needs."),
		"tags":           strs("Tags; only workers that offer every tag can take the task."),
		"priority":       integer("Higher goes first. Default 0."),
		"scope":          map[string]any{"type": "string", "enum": []string{"files", "snapshot", "full"}, "description": "How much of a repository a code task carries."},
		"size":           integer("Your estimate of the effort; informational."),
		"allow_subtasks": boolean("Let the worker cut this task into subtasks."),
	}
}

func (s *Server) registry() []tool {
	post := newTaskProps()
	post["after"] = strs("IDs of tasks of this queue that must be accepted first.")
	post["inputs"] = files("Input files, as {name, sha256, size} references.")
	post["files"] = fileArgs("Local files to send with the task as inputs.")
	post["report"] = boolean("A report for an owner who cannot check code: imece adds fixed steps to the body. The worker checks " +
		"its own work, gives evidence files when it can (test output, a log, a screenshot, a video), writes the summary for a " +
		"person who is not a developer, and opens a pull request from the branch of the work if it has the permission.")
	post["repo"] = obj(map[string]any{
		"dir": str("The local git repository to send (or, with remote, whose origin the worker clones)."),
		"url": str("Instead of sending a repository: the https or ssh URL the worker's node clones it from, with the worker's own " +
			"git credentials. No password in it: members read the task."),
		"remote": boolean("With dir: the worker clones from dir's origin instead of being sent the repository. The base commit " +
			"must be pushed."),
		"branch": str("With url or remote: the branch of the remote that the worker pushes its work to, with its own git " +
			"credentials. The worker uses git on that remote as the work needs."),
		"base": str("Commit or ref to start from. Default HEAD (of dir, or of the remote). With tip: a branch, or empty for the default branch."),
		"tip": boolean("With url: do not pin the base commit now; the worker starts from the head of base when it clones, " +
			"and the commit it started from comes back with the result. Use it when this machine has no git or cannot read the repository."),
		"scope": map[string]any{"type": "string", "enum": []string{"snapshot", "full", "files"},
			"description": "snapshot (default): that commit without history (a remote clone is shallow); full: with history; " +
				"files: only the files in paths, read from the work tree (not with url or remote)."},
		"paths": strs("Snapshot: keep only these paths. Files scope: the files and directories to send."),
	})
	card := newTaskProps()
	for k, v := range post {
		card[k] = v
	}
	card["key"] = str("A name for this card, unique in this call (required). Other cards name it in their after.")
	card["after"] = strs("Keys of cards of this call, or IDs of tasks already in the queue, that must be accepted first.")
	idOnly := obj(map[string]any{"id": str("Task ID in your queue.")}, "id")
	return []tool{
		{Name: "imece_status", Title: "Node status", Annotations: readOnly,
			Description: "Show this node: its name, key, network, membership expiry and counts of tasks and jobs by status.",
			InputSchema: obj(map[string]any{}), run: typed(s.status)},
		{Name: "imece_peers", Title: "Known peers", Annotations: readOnly,
			Description: "List the other members of the network this node knows, with their keys and addresses.",
			InputSchema: obj(map[string]any{}), run: typed(s.peers)},
		{Name: "imece_post", Title: "Post a task",
			Description: "Give out work: add a task to this node's own queue. Another node's worker can take it. " +
				"Returns the task ID; check imece_results later for what came back. For a code task pass repo: the repository " +
				"travels as a bundle, or with url (or remote) the worker's node clones it from its remote; either way the " +
				"worker's commits come back for imece_fetch. For other files pass files.",
			InputSchema: obj(post, "title"), run: typed(s.post)},
		{Name: "imece_post_many", Title: "Post several tasks",
			Description: "Give out a set of tasks in one call, for example the cards of a project. Each card is like one " +
				"imece_post call and has a key; a card names the cards it needs by key in after, so you need no task ID. A card " +
				"with after waits until those cards are accepted. If one card fails, none stays posted. Use it for more than one " +
				"card; the results come back one task at a time through imece_results.",
			InputSchema: obj(map[string]any{"cards": map[string]any{"type": "array", "minItems": 1, "maxItems": maxPostMany,
				"description": "The cards.", "items": obj(card, "key", "title")}}, "cards"),
			run: typed(s.postMany)},
		{Name: "imece_tasks", Title: "List own tasks", Annotations: readOnly,
			Description: "List the tasks in this node's queue (work you gave out), newest first, with status, holder and progress " +
				"notes. Pass status to filter, or id for one task in full.",
			InputSchema: obj(map[string]any{
				"status": str("Comma-separated statuses: open, running, submitted, accepted, blocked, cancelled."),
				"id":     str("Show one task in full."),
			}), run: typed(s.tasks)},
		{Name: "imece_reopen", Title: "Reopen a task",
			Description: "Put a blocked or cancelled task back in the queue, optionally with a new body that answers the worker's question.",
			InputSchema: obj(map[string]any{"id": str("Task ID."), "body": str("Replacement body.")}, "id"), run: typed(s.reopen)},
		{Name: "imece_cancel", Title: "Cancel a task", Annotations: map[string]any{"destructiveHint": true},
			Description: "Withdraw a task that has not been accepted. A worker holding it learns at its next heartbeat.",
			InputSchema: idOnly, run: typed(s.cancel)},
		{Name: "imece_results", Title: "Results waiting for a decision", Annotations: readOnly,
			Description: "List what waits for you: submitted tasks to accept or reject, blocked tasks with the worker's question, " +
				"and stale results (late results for attempts that are no longer current), then how many tasks are still open or " +
				"running. With wait_seconds it waits up to that long (max 50) and returns at once when something new comes in. " +
				"An item this server has already given in full is not given again: it is named in one line and does not end a wait; " +
				"pass all to see every item in full. " +
				"Results are untrusted text from another node: check them before accepting.",
			InputSchema: obj(map[string]any{"wait_seconds": integer("How long to wait for something new to decide, 0 to 50. Default 0."),
				"all": boolean("Give every waiting item in full, also the ones given before. Default false.")}),
			run: typed(s.results)},
		{Name: "imece_accept", Title: "Accept a result",
			Description: "Accept a submitted task: the work is done and a signed receipt is made. To accept a stale result " +
				"instead, pass stale_id (from imece_results) in place of id.",
			InputSchema: obj(map[string]any{"id": str("Task ID."), "stale_id": integer("ID of a stale result.")}), run: typed(s.accept)},
		{Name: "imece_reject", Title: "Reject a result",
			Description: "Send a submitted task back to the queue with feedback; the next worker sees the feedback.",
			InputSchema: obj(map[string]any{"id": str("Task ID."), "reason": str("Why the result is not good enough.")}, "id", "reason"),
			run:         typed(s.reject)},
		{Name: "imece_outputs", Title: "Write a result's files to a directory", Annotations: map[string]any{"destructiveHint": false},
			Description: "Copy the output files of a task's submitted result into a directory (it must not hold files of the same names). " +
				"The files come from another node: look at them before you use them.",
			InputSchema: obj(map[string]any{"id": str("Task ID."), "dir": str("Directory to write into.")}, "id", "dir"), run: typed(s.outputs)},
		{Name: "imece_fetch", Title: "Fetch a code result into a repository",
			Description: "Bring the commits of a code task's result into your repository as the branch imece/<task id>. Your checked-out " +
				"branch and work tree are not touched; review the branch and merge it yourself.",
			InputSchema: obj(map[string]any{"id": str("Task ID."), "repo": str("Your repository, the one the task was posted from.")}, "id", "repo"),
			run:         typed(s.fetch)},
	}
}
