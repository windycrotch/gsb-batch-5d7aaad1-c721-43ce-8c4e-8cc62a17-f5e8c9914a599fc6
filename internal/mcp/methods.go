package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"imece/internal/localapi"
)

type meta struct {
	Meta map[string]json.RawMessage `json:"_meta"`
}

// handle answers one request. The result of a request in the stateless era
// carries "resultType": "complete".
func (s *Server) handle(ctx context.Context, m message) (any, *rpcError) {
	modern, rerr := requestEra(m)
	if rerr != nil {
		return nil, rerr
	}
	res, rerr := s.method(ctx, m)
	if rerr != nil || !modern {
		return res, rerr
	}
	if obj, ok := res.(map[string]any); ok {
		obj["resultType"] = "complete"
	}
	return res, nil
}

// requestEra tells whether a request is a stateless one, and refuses a
// protocol version this server does not speak.
func requestEra(m message) (bool, *rpcError) {
	var p meta
	if json.Unmarshal(m.Params, &p) != nil {
		return false, nil
	}
	raw, ok := p.Meta[metaVersion]
	if !ok {
		return false, nil
	}
	var v string
	_ = json.Unmarshal(raw, &v)
	if v != ModernVersion {
		return false, &rpcError{codeUnsupportedVerson, "Unsupported protocol version",
			map[string]any{"supported": supported(), "requested": v}}
	}
	return true, nil
}

func supported() []string { return append([]string{ModernVersion}, LegacyVersions...) }

func (s *Server) method(ctx context.Context, m message) (any, *rpcError) {
	switch m.Method {
	case "initialize":
		return s.initialize(m.Params), nil
	case "server/discover":
		return map[string]any{
			"supportedVersions": []string{ModernVersion},
			"capabilities":      capabilities(),
			"_meta":             map[string]any{metaServer: s.serverInfo()},
			"instructions":      s.instructions(),
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools}, nil
	case "tools/call":
		return s.callTool(ctx, m.Params)
	case "prompts/list":
		return map[string]any{"prompts": prompts}, nil
	case "prompts/get":
		return s.getPrompt(m.Params)
	}
	return nil, &rpcError{codeMethodNotFound, "method not found: " + m.Method, nil}
}

func capabilities() map[string]any {
	return map[string]any{"tools": map[string]any{}, "prompts": map[string]any{}}
}

func (s *Server) serverInfo() map[string]string {
	return map[string]string{"name": "imece", "title": "imece", "version": s.version}
}

// initialize negotiates a legacy revision: the client's own when this server
// speaks it, else the newest one.
func (s *Server) initialize(params json.RawMessage) any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	version := LegacyVersions[0]
	if slices.Contains(LegacyVersions, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    capabilities(),
		"serverInfo":      s.serverInfo(),
		"instructions":    s.instructions(),
	}
}

// instructions are the server's instructions, with a note when the installed
// commands are out of date.
func (s *Server) instructions() string {
	text := s.texts.text("instructions")
	if stale := s.staleText(); stale != "" {
		return text + "\n\n" + stale
	}
	return text
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return nil, &rpcError{codeInvalidParams, "tools/call needs a tool name", nil}
	}
	for _, t := range s.tools {
		if t.Name != p.Name {
			continue
		}
		text, err := t.run(ctx, p.Arguments)
		if errors.Is(err, localapi.ErrNotRunning) {
			return toolResult(s.notRunning(), true), nil
		}
		if err != nil {
			return toolResult(err.Error(), true), nil
		}
		return toolResult(text, false), nil
	}
	return nil, &rpcError{codeInvalidParams, "unknown tool: " + p.Name, nil}
}

// notRunning tells the agent what to do when the node is down: start it first,
// then call the tool again.
func (s *Server) notRunning() string {
	if s.notRunningText != "" {
		return s.notRunningText
	}
	how := "run `imece node` in the background"
	if s.startCmd != "" {
		how = "run `" + s.startCmd + "` in the background"
	}
	return "The imece node is not running, so no imece tool works yet. Start the node first: " + how +
		" (it keeps running; do not wait for it to end), or ask the user to open the imece app and press Start the node." +
		" Then call this tool again. If starting fails because this machine has no network yet, ask the user to make or join one in the imece app."
}

func toolResult(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": isError,
	}
}
