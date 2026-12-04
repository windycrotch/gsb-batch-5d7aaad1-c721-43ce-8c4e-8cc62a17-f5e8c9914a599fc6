package launcher

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"imece/internal/agentrun"
	"imece/internal/node"
)

// The agent: the launcher runs a coding agent (Claude Code, Cursor or Codex) for each task
// that a node of this machine takes (package agentrun), one task after another, and
// shows what it does. It works for the worker when the machine has one (a
// node never takes the tasks it gives out), else for the node.

// agentFile keeps, in the node folder, what the page last started the agent
// with, so that the page can offer it again.
const agentFile = "agent.json"

type agentSettings struct {
	Tags    string `json:"tags"`
	Agent   string `json:"agent"`   // the ID of the coding agent; "" is the default
	Command string `json:"command"` // its command; "" looks for it
}

// AgentState is what the page shows of the agent.
type AgentState struct {
	agentrun.Status
	For     string               `json:"for"`     // "worker" or "node": whose tasks it does
	NodeUp  bool                 `json:"node_up"` // that node runs, so the agent can start
	Tags    string               `json:"tags_setting"`
	AgentID string               `json:"agent_setting"`
	Cmd     string               `json:"command_setting"`
	Agents  []agentrun.AgentInfo `json:"agents"` // the agents to choose from
}

// agentTarget is the folder of the node whose tasks the agent does, and its
// name on the page.
func (s *Server) agentTarget() (string, string) {
	if s.workerState() != nil {
		return WorkerDir(s.nodeDir()), "worker"
	}
	return s.nodeDir(), "node"
}

func (s *Server) agentSettings() agentSettings {
	var a agentSettings
	if raw, err := os.ReadFile(filepath.Join(s.nodeDir(), agentFile)); err == nil {
		_ = json.Unmarshal(raw, &a)
	}
	return a
}

func (s *Server) agentState() *AgentState {
	if !s.configured() {
		return nil
	}
	dir, who := s.agentTarget()
	set := s.agentSettings()
	if set.Agent == "" {
		set.Agent = agentrun.DefaultAgent
	}
	st := &AgentState{Status: s.agent.Status(), For: who, NodeUp: node.Running(dir),
		Tags: set.Tags, AgentID: set.Agent, Cmd: set.Command, Agents: agentrun.Agents()}
	if st.Phase == agentrun.PhaseStopped {
		st.Dir = dir
	}
	return st
}

func (s *Server) handleAgentStart(w http.ResponseWriter, r *http.Request) {
	var b agentSettings
	if err := decode(r, &b); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.configured() {
		writeError(w, http.StatusConflict, "make a network or join one first")
		return
	}
	dir, who := s.agentTarget()
	if !node.Running(dir) {
		s.agent.Note("error", "Cannot start the agent: the "+who+" does not run. Start it first.")
		writeError(w, http.StatusConflict, "start the "+who+" first: the agent does its tasks")
		return
	}
	b.Tags, b.Agent, b.Command = strings.TrimSpace(b.Tags), strings.TrimSpace(b.Agent), strings.TrimSpace(b.Command)
	var tags []string
	for _, t := range strings.Split(b.Tags, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tags = append(tags, t)
		}
	}
	if raw, err := json.Marshal(b); err == nil {
		_ = os.WriteFile(filepath.Join(s.nodeDir(), agentFile), raw, 0o600)
	}
	if err := s.agent.Start(agentrun.Options{Dir: dir, Agent: b.Agent, Command: b.Command, Tags: tags, Texts: s.opt.Texts}); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.state())
}

// stopAgent ends the agent and the task's process; a task in work stays with
// the node.
func (s *Server) stopAgent() bool { return s.agent.Stop(stopTimeout) }

// stopAgentFor ends the agent when it does the tasks of the node in dir,
// which is about to stop.
func (s *Server) stopAgentFor(dir string) bool {
	if st := s.agent.Status(); st.Phase != agentrun.PhaseStopped && filepath.Clean(st.Dir) == filepath.Clean(dir) {
		return s.stopAgent()
	}
	return true
}

func (s *Server) handleAgentStop(w http.ResponseWriter, _ *http.Request) {
	if !s.stopAgent() {
		writeError(w, http.StatusGatewayTimeout, "the agent is still stopping")
		return
	}
	writeJSON(w, http.StatusOK, s.state())
}

// handleAgentLog gives the log entries after the sequence number "after",
// the last "limit" of them (default 1000, at most 5000), and the agent's
// state. The log page (/agent) asks for it again and again.
func (s *Server) handleAgentLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = 1000
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": s.agent.Log(after, min(limit, 5000)),
		"agent":   s.agentState(),
		"now":     time.Now().UnixMilli(),
	})
}
