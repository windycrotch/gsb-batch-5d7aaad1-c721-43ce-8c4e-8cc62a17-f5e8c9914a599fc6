package mcp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/localapi"
	"imece/internal/mcp"
)

// A client with no node behind it: initialize and tools/list work, a tool
// says the node is down.
func newHTTP(t *testing.T) *httptest.Server {
	t.Helper()
	missing := filepath.Join(t.TempDir(), localapi.FileName)
	h := mcp.NewHTTP(func() *mcp.Server {
		s := mcp.New(localapi.NewClientAt(missing), "test")
		s.SetNotRunning("down: start it on the app page")
		return s
	})
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func post(t *testing.T, url, session, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if session != "" {
		req.Header.Set(mcp.SessionHeader, session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func TestHTTPSessionAndTools(t *testing.T) {
	ts := newHTTP(t)
	resp, out := post(t, ts.URL, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	sid := resp.Header.Get(mcp.SessionHeader)
	if resp.StatusCode != 200 || sid == "" || out["result"] == nil {
		t.Fatalf("initialize: %d %q %v", resp.StatusCode, sid, out)
	}
	if resp, _ := post(t, ts.URL, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); resp.StatusCode != 202 {
		t.Fatalf("notification: %d", resp.StatusCode)
	}
	_, out = post(t, ts.URL, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools, _ := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) < 10 {
		t.Fatalf("tools/list: %v", out)
	}
	_, out = post(t, ts.URL, sid, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"imece_status","arguments":{}}}`)
	res, _ := out["result"].(map[string]any)
	text, _ := json.Marshal(res)
	if res["isError"] != true || !strings.Contains(string(text), "down: start it on the app page") {
		t.Fatalf("a tool with the node down: %s", text)
	}
}

func TestHTTPWithoutASessionIsStatelessAndAnUnknownSessionIs404(t *testing.T) {
	ts := newHTTP(t)
	if resp, out := post(t, ts.URL, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); resp.StatusCode != 200 || out["result"] == nil {
		t.Fatalf("ping with no session: %d %v", resp.StatusCode, out)
	}
	if resp, _ := post(t, ts.URL, "nope", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); resp.StatusCode != 404 {
		t.Fatalf("unknown session: %d", resp.StatusCode)
	}
}

func TestHTTPRefusesWhatItDoesNotServe(t *testing.T) {
	ts := newHTTP(t)
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 || !strings.Contains(resp.Header.Get("Allow"), "POST") {
		t.Fatalf("GET: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, out := post(t, ts.URL, "", "not json"); resp.StatusCode != 400 || out["error"] == nil {
		t.Fatalf("bad JSON: %d %v", resp.StatusCode, out)
	}
	if resp, _ := post(t, ts.URL, "", `{"jsonrpc":"1.0","id":1,"method":"ping"}`); resp.StatusCode != 400 {
		t.Fatalf("wrong version: %d", resp.StatusCode)
	}
}

// What one client was shown stays with its session.
func TestHTTPSessionsAreSeparate(t *testing.T) {
	ts := newHTTP(t)
	r1, _ := post(t, ts.URL, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r2, _ := post(t, ts.URL, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if a, b := r1.Header.Get(mcp.SessionHeader), r2.Header.Get(mcp.SessionHeader); a == "" || a == b {
		t.Fatalf("sessions %q %q", a, b)
	}
}
