package agentrun

import (
	"context"
	"os/exec"

	"imece/internal/proto"
)

// Agent is a coding agent that the runner starts once for each run of a
// task. The runner does all of imece's part: it waits for a task, renews the
// lease, ends the agent when the task is withdrawn, hands the task back from
// ResultFile, and keeps the log. An Agent says only how to find its command,
// how to start it for one run, and how to read what it prints. A new coding
// agent is a new Agent in agents; nothing else changes.
type Agent interface {
	// ID is the agent's short name in settings, for example "claude".
	ID() string
	// Name is the agent's name for people, for example "Claude Code".
	Name() string
	// Find gives the command to run: given (a path, or a name on the PATH
	// of env), or, when given is "", the agent's own command on that PATH or
	// in its usual install folders.
	Find(given string, env []string) (string, error)
	// Command makes the process of one run, with its arguments, its
	// directory and its input. The runner sets its environment, takes its
	// output and stops it.
	Command(ctx context.Context, bin string, run Run) *exec.Cmd
	// Parser reads what the agent prints, line by line, into out.
	Parser(out Output) Parser
}

// Run is one run of an agent for a task.
type Run struct {
	// Home is the folder where every run starts, the same for all tasks
	// (an agent that puts its directory in its prompt keeps its prompt
	// cache that way). An agent that does not care can start in WorkDir.
	Home string
	// WorkDir is the task's work directory: the agent works there.
	WorkDir string
	// Name is the name of the run's session: imece-worker:<task> <title>.
	Name string
	// Prompt is the task and the steps for it (agent-task.md).
	Prompt string
}

// Output takes what a Parser reads.
type Output interface {
	// Log puts a line in the log; kind is agent (the agent's text), tool (a
	// tool call), output (a tool's answer), result (the end of the run),
	// info or error.
	Log(kind, text string)
	// ToolCall counts a tool call of the agent.
	ToolCall()
}

// Parser reads an agent's output.
type Parser interface {
	// Line reads one line of the output.
	Line(line []byte)
	// End is what the run took, and the error the agent reported, if any;
	// it is called after the last line.
	End() (proto.Effort, string)
}

// DefaultAgent is the agent when none is named.
const DefaultAgent = "claude"

// agents are the coding agents the runner can start.
var agents = []Agent{claudeAgent{}, cursorAgent{}, codexAgent{}}

// AgentInfo names an agent for a page.
type AgentInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Agents lists the agents the runner can start.
func Agents() []AgentInfo {
	out := make([]AgentInfo, 0, len(agents))
	for _, a := range agents {
		out = append(out, AgentInfo{ID: a.ID(), Name: a.Name()})
	}
	return out
}

// agentByID finds an agent; "" is DefaultAgent.
func agentByID(id string) (Agent, bool) {
	if id == "" {
		id = DefaultAgent
	}
	for _, a := range agents {
		if a.ID() == id {
			return a, true
		}
	}
	return nil, false
}
