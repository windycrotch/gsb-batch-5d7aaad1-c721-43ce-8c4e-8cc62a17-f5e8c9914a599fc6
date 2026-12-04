package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"imece/internal/identity"
	"imece/internal/localapi"
	"imece/internal/node"
)

// The texts themselves are Markdown files in prompts/ (see texts.go):
// instructions.md, the prompts todo.md and project.md for giving work,
// agent-task.md for the agent the imece app runs for each task (it ends a
// task with a file: agent-finish.md), and the shared steps and rules they
// include. Taking work through MCP is gone: a machine takes work with the
// app's agent.

// AgentPrompt is the whole prompt of the agent that the imece app runs for one
// task (see package agentrun): the steps and rules of agent-task.md, then the
// task: the agent ends it with a file, and the app keeps the lease.
// in is where the task's files are; note, when not empty, is put in before
// the task; nodeDir is the node folder the agent must keep out of.
func (t Texts) AgentPrompt(job node.Job, in localapi.InputsResponse, names map[identity.PublicKey]string, nodeDir, note string) string {
	task := renderJob(job, nameBook(names)) + "\n" + renderInputs(in, len(job.Grant.Task.Inputs))
	if note != "" {
		note = "\n" + note + "\n"
	}
	return strings.NewReplacer("{{NODE_DIR}}", nodeDir, "{{NOTE}}", note, "{{TASK}}", task).Replace(t.text("agent-task"))
}

// Names labels this node and its peers by key, best effort: a failure gives
// fewer labels.
func Names(ctx context.Context, api *localapi.Client) map[identity.PublicKey]string {
	return (&Server{api: api}).names(ctx)
}

type promptArg struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

type promptInfo struct {
	Name        string      `json:"name"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Arguments   []promptArg `json:"arguments"`
}

var prompts = []promptInfo{{
	Name:        "project",
	Title:       "Run a whole project on the imece network",
	Description: "Plan a project in waves of independent task cards, give each wave to the network, merge the accepted results into one branch, then start the next wave.",
	Arguments:   []promptArg{{Name: "request", Description: "The project, in your own words (for example: port this repository to Go). Optional: without it the agent asks."}},
}, {
	Name:        "report",
	Title:       "Report a problem or a request to the imece network",
	Description: "For a person who is not a developer: turn a report into one task card that a developer's agent does and checks itself, then show the result and its evidence in plain words.",
	Arguments:   []promptArg{{Name: "request", Description: "The problem or the request, in your own words. Optional: without it the agent asks."}},
}, {
	Name:        "todo",
	Title:       "Give work to the imece network",
	Description: "Cut a piece of work into task cards, post them to the network, then check and accept what comes back.",
	Arguments:   []promptArg{{Name: "request", Description: "The work to give out, in your own words. Optional: without it the agent asks."}},
}}

// getPrompt renders a prompt, or reports an unknown one.
func (s *Server) getPrompt(params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &rpcError{codeInvalidParams, "prompts/get needs a prompt name", nil}
	}
	var text string
	switch p.Name {
	case "todo", "project", "report":
		req := ". Ask me what the work is first."
		if r := strings.TrimSpace(p.Arguments["request"]); r != "" {
			req = ":\n\n" + r
		}
		text = strings.ReplaceAll(s.texts.text(p.Name), "{{REQUEST}}", req)
	default:
		return nil, &rpcError{codeInvalidParams, "unknown prompt: " + p.Name, nil}
	}
	var desc string
	for _, x := range prompts {
		if x.Name == p.Name {
			desc = x.Description
		}
	}
	return map[string]any{
		"description": desc,
		"messages": []map[string]any{{
			"role":    "user",
			"content": map[string]string{"type": "text", "text": text},
		}},
	}, nil
}

// CommandText renders a prompt as a client's own command file ("imece-todo",
// "imece-project", "imece-report"), for clients that run a command by a name the user types.
// arg is the client's placeholder for the text after the command, such as
// $ARGUMENTS; empty means the client adds that text after the prompt itself.
func (t Texts) CommandText(name, arg string) (string, bool) {
	given := "the text after this command"
	if arg != "" {
		given = `"` + arg + `"`
	}
	switch name {
	case "todo", "project", "report":
		req := ". The work is " + given + "; if it is empty, ask me what the work is first."
		if arg != "" {
			req = ":\n\n" + arg + "\n\nIf nothing is written above, ask me what the work is first."
		}
		return strings.ReplaceAll(t.text(name), "{{REQUEST}}", req), true
	}
	return "", false
}
