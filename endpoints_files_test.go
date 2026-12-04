package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v3"
)

// testServer spins up a real HTTP server backed by a real filesystem directory and a fake
// process, so the batch file API is exercised through its real entrypoint and real filesystem.
type testServer struct {
	t         *testing.T
	connector *Connector
	server    *httptest.Server
	directory string
	process   *ExposedProcess
}

const (
	testUsername     = "admin"
	testPassword     = "password"
	testPasswordHash = "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
)

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	dir := t.TempDir()
	usersPath := filepath.Join(dir, "users.json")
	if err := os.WriteFile(usersPath, []byte(`{"`+testUsername+`": "`+testPasswordHash+`"}`), 0644); err != nil {
		t.Fatal(err)
	}
	oldUsersPath := UsersJsonPath
	UsersJsonPath = usersPath
	t.Cleanup(func() { UsersJsonPath = oldUsersPath })

	connector := InitializeConnector(&Config{Logging: LoggingConfig{Enabled: false}})
	serverDir := filepath.Join(dir, "server")
	if err := os.MkdirAll(serverDir, 0755); err != nil {
		t.Fatal(err)
	}
	process := &ExposedProcess{
		Process: &Process{Name: "test", ServerConfig: ServerConfig{Directory: serverDir}},
		Clients: xsync.NewMapOf[chan interface{}, string](),
	}
	connector.Processes.Store("test", process)

	mux := connector.GetMux(false)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		connector.Authenticator.Close()
	})
	return &testServer{t: t, connector: connector, server: srv, directory: serverDir, process: process}
}

// login authenticates against the real login endpoint and returns the bearer token. The memory
// authenticator loads the users file asynchronously, so a fresh server may reject the first
// login; retry briefly until it succeeds.
func (s *testServer) login() string {
	s.t.Helper()
	for attempt := 0; attempt < 100; attempt++ {
		token, status, body := s.tryLogin()
		if token != "" {
			return token
		}
		if status != http.StatusUnauthorized {
			s.t.Fatalf("login failed: %d %s", status, body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("login kept being rejected: users.json was never loaded")
	return ""
}

func (s *testServer) tryLogin() (string, int, string) {
	req, err := http.NewRequest("GET", s.server.URL+"/login", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Username", testUsername)
	req.Header.Set("Password", testPassword)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, string(body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		s.t.Fatalf("login response is not valid JSON: %s (%s)", err, body)
	}
	return out.Token, resp.StatusCode, string(body)
}

func (s *testServer) patchBatch(token string, ops []map[string]string) (int, filesEndpointPatchResponse, string) {
	s.t.Helper()
	body, err := json.Marshal(map[string]interface{}{"operations": ops})
	if err != nil {
		s.t.Fatal(err)
	}
	return s.patchBatchRaw(token, body)
}

func (s *testServer) patchBatchRaw(token string, body []byte) (int, filesEndpointPatchResponse, string) {
	s.t.Helper()
	req, err := http.NewRequest("PATCH", s.server.URL+"/server/test/files", bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	var out filesEndpointPatchResponse
	if len(respBody) != 0 {
		if err := json.Unmarshal(respBody, &out); err != nil {
			s.t.Fatalf("response is not valid JSON: %s (%s)", err, respBody)
		}
	}
	return resp.StatusCode, out, string(respBody)
}

func (s *testServer) writeFile(rel, content string) {
	s.t.Helper()
	p := s.path(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *testServer) readFile(rel string) string {
	s.t.Helper()
	b, err := os.ReadFile(s.path(rel))
	if err != nil {
		s.t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}

func (s *testServer) path(rel string) string {
	return filepath.Join(s.directory, filepath.FromSlash(rel))
}

func (s *testServer) exists(rel string) bool {
	_, err := os.Lstat(s.path(rel))
	return err == nil
}

// snapshot returns a map of relative paths to a serialization of their content (or of the
// directory tree for folders), ignoring the transaction temporary folders.
func (s *testServer) snapshot() map[string]string {
	s.t.Helper()
	out := make(map[string]string)
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".octyne-transaction-") {
			continue
		}
		out[entry.Name()] = s.walk(s.path(entry.Name()))
	}
	return out
}

func (s *testServer) walk(p string) string {
	s.t.Helper()
	info, err := os.Lstat(p)
	if err != nil {
		s.t.Fatal(err)
	}
	if info.IsDir() {
		entries, err := os.ReadDir(p)
		if err != nil {
			s.t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString("dir[")
		for _, e := range entries {
			b.WriteString(e.Name() + "=" + s.walk(filepath.Join(p, e.Name())) + ";")
		}
		b.WriteString("]")
		return b.String()
	}
	b, err := os.ReadFile(p)
	if err != nil {
		s.t.Fatal(err)
	}
	return "file:" + string(b)
}

func (s *testServer) assertNoTempFolders() {
	s.t.Helper()
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".octyne-transaction-") {
			s.t.Fatalf("temporary transaction folder was not cleaned up: %s", e.Name())
		}
	}
}

func equalSnapshots(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if b[k] != a[k] {
			return false
		}
	}
	return true
}

// TestBatchSuccess covers a successful batch of mv, cp and rm operations.
func TestBatchSuccess(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "hello")
	s.writeFile("b.txt", "world")

	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "mv", "src": "/a.txt", "dest": "/c.txt"},
		{"operation": "cp", "src": "/b.txt", "dest": "/d.txt"},
		{"operation": "rm", "path": "/b.txt"},
	})
	if status != http.StatusOK || !out.Success || len(out.Errors) != 0 {
		t.Fatalf("expected success, got %d %s", status, raw)
	}
	if got := s.readFile("c.txt"); got != "hello" {
		t.Fatalf("c.txt = %q", got)
	}
	if got := s.readFile("d.txt"); got != "world" {
		t.Fatalf("d.txt = %q", got)
	}
	if s.exists("a.txt") || s.exists("b.txt") {
		t.Fatalf("source files were not moved/removed")
	}
	s.assertNoTempFolders()
}

// TestBatchEmptyOperationsIsSuccess covers an empty operation list: success and no temp folder.
func TestBatchEmptyOperationsIsSuccess(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "hello")

	status, out, raw := s.patchBatch(token, []map[string]string{})
	if status != http.StatusOK || !out.Success || len(out.Errors) != 0 {
		t.Fatalf("expected success, got %d %s", status, raw)
	}
	s.assertNoTempFolders()
	// An absent operations key is also an empty batch.
	status, out, raw = s.patchBatchRaw(token, []byte(`{}`))
	if status != http.StatusOK || !out.Success {
		t.Fatalf("expected success for empty body, got %d %s", status, raw)
	}
	if got := s.readFile("a.txt"); got != "hello" {
		t.Fatalf("a.txt = %q", got)
	}
	s.assertNoTempFolders()
}

// TestBatchInvalidRequestRejectedBeforeChanges covers malformed bodies and path escapes, which
// must be rejected before any file changes.
func TestBatchInvalidRequestRejectedBeforeChanges(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "hello")
	s.writeFile("sub/nested.txt", "nested")
	before := s.snapshot()

	// Malformed JSON.
	status, _, raw := s.patchBatchRaw(token, []byte(`{"operations": [`))
	if status != http.StatusBadRequest || !strings.Contains(raw, "Invalid JSON body") {
		t.Fatalf("expected 400 invalid JSON, got %d %s", status, raw)
	}
	// Trailing garbage after valid JSON.
	status, _, raw = s.patchBatchRaw(token, []byte(`{"operations": []} garbage`))
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for trailing data, got %d %s", status, raw)
	}
	// Path escapes for each operation kind, including the server directory itself.
	for _, ops := range [][]map[string]string{
		{{"operation": "mv", "src": "../outside.txt", "dest": "/b.txt"}},
		{{"operation": "mv", "src": "/a.txt", "dest": "../outside.txt"}},
		{{"operation": "cp", "src": "/a.txt", "dest": "../../outside.txt"}},
		{{"operation": "rm", "path": "../outside.txt"}},
		{{"operation": "rm", "path": "/"}},
		{{"operation": "mv", "src": "/", "dest": "/x"}},
		{{"operation": "nope", "src": "/a.txt", "dest": "/x"}},
	} {
		status, out, raw := s.patchBatch(token, ops)
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d %s", ops, status, raw)
		}
		if out.Success || len(out.Errors) == 0 {
			t.Fatalf("expected validation errors for %v, got %s", ops, raw)
		}
	}
	// A batch whose earlier operations are valid but whose last one escapes must also be
	// rejected without any change.
	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "mv", "src": "/a.txt", "dest": "/moved.txt"},
		{"operation": "rm", "path": "/sub/nested.txt"},
		{"operation": "cp", "src": "/a.txt", "dest": "../escape.txt"},
	})
	if status != http.StatusBadRequest || out.Success {
		t.Fatalf("expected 400 for mixed batch, got %d %s", status, raw)
	}

	if after := s.snapshot(); !equalSnapshots(before, after) {
		t.Fatalf("filesystem changed on rejected request:\nbefore=%v\nafter=%v", before, after)
	}
	s.assertNoTempFolders()
}

// TestBatchPartialFailureRollsBack covers a mid-batch failure after cp, mv and rm have run; the
// directory must return to its exact pre-request state.
func TestBatchPartialFailureRollsBack(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "AA")
	s.writeFile("dir/b.txt", "BB")
	s.writeFile("sub/nested.txt", "NN")
	before := s.snapshot()

	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "cp", "src": "/a.txt", "dest": "/a-copy.txt"},
		{"operation": "mv", "src": "/dir/b.txt", "dest": "/b-moved.txt"},
		{"operation": "rm", "path": "/sub/nested.txt"},
		{"operation": "cp", "src": "/a.txt", "dest": "/missing/x.txt"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("expected the failing operation's 400, got %d %s", status, raw)
	}
	if out.Success || len(out.Errors) == 0 || out.Errors[0].Index != 3 {
		t.Fatalf("expected a single error at index 3, got %s", raw)
	}
	if after := s.snapshot(); !equalSnapshots(before, after) {
		t.Fatalf("rollback did not restore the directory:\nbefore=%v\nafter=%v", before, after)
	}
	if got := s.readFile("dir/b.txt"); got != "BB" {
		t.Fatalf("dir/b.txt = %q", got)
	}
	if got := s.readFile("sub/nested.txt"); got != "NN" {
		t.Fatalf("sub/nested.txt = %q", got)
	}
	if s.exists("a-copy.txt") || s.exists("b-moved.txt") {
		t.Fatalf("copy/move artifacts were left behind")
	}
	s.assertNoTempFolders()
}

// TestBatchRollbackOfRmRestoresDeletion verifies a successful rm followed by a failure restores
// the removed object from the temporary folder, including folders.
func TestBatchRollbackOfRmRestoresDeletion(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("keep.txt", "KEEP")
	s.writeFile("victim.txt", "VICTIM")
	s.writeFile("victimdir/inner.txt", "INNER")
	before := s.snapshot()

	status, _, raw := s.patchBatch(token, []map[string]string{
		{"operation": "rm", "path": "/victim.txt"},
		{"operation": "rm", "path": "/victimdir"},
		{"operation": "mv", "src": "/keep.txt", "dest": "/missing/dead.txt"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", status, raw)
	}
	if after := s.snapshot(); !equalSnapshots(before, after) {
		t.Fatalf("rollback did not restore deletions:\nbefore=%v\nafter=%v", before, after)
	}
	if got := s.readFile("victim.txt"); got != "VICTIM" {
		t.Fatalf("victim.txt = %q", got)
	}
	if got := s.readFile("victimdir/inner.txt"); got != "INNER" {
		t.Fatalf("victimdir/inner.txt = %q", got)
	}
	s.assertNoTempFolders()
}

// TestBatchReverseOrderRollback covers dependent operations on the same path: a cp then rm of
// the same path, followed by a failure. Rollback must run in reverse order (undo rm, then undo
// cp) and leave the paths exactly as they were before the request.
func TestBatchReverseOrderRollbackSamePath(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("src.txt", "ORIGINAL")
	before := s.snapshot()

	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "cp", "src": "/src.txt", "dest": "/copy.txt"},
		{"operation": "rm", "path": "/copy.txt"},
		{"operation": "cp", "src": "/src.txt", "dest": "/missing/x.txt"},
	})
	if status != http.StatusBadRequest || len(out.Errors) == 0 || out.Errors[0].Index != 2 {
		t.Fatalf("expected 400 at index 2, got %d %s", status, raw)
	}
	if after := s.snapshot(); !equalSnapshots(before, after) {
		t.Fatalf("rollback did not restore pre-request state:\nbefore=%v\nafter=%v", before, after)
	}
	if got := s.readFile("src.txt"); got != "ORIGINAL" {
		t.Fatalf("src.txt = %q", got)
	}
	if s.exists("copy.txt") {
		t.Fatalf("copy.txt should not exist after rollback")
	}
	s.assertNoTempFolders()
}

// TestBatchRollbackThenRetry checks that after a rolled-back batch, the same paths can be
// operated on normally by a subsequent request.
func TestBatchRollbackThenRetry(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "AA")
	s.writeFile("b.txt", "BB")

	status, _, raw := s.patchBatch(token, []map[string]string{
		{"operation": "mv", "src": "/a.txt", "dest": "/moved-a.txt"},
		{"operation": "rm", "path": "/b.txt"},
		{"operation": "cp", "src": "/a.txt", "dest": "/bad/x.txt"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", status, raw)
	}
	if got := s.readFile("a.txt"); got != "AA" {
		t.Fatalf("a.txt was not restored, got %q", got)
	}
	if got := s.readFile("b.txt"); got != "BB" {
		t.Fatalf("b.txt was not restored, got %q", got)
	}

	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "mv", "src": "/a.txt", "dest": "/moved-a.txt"},
		{"operation": "rm", "path": "/b.txt"},
	})
	if status != http.StatusOK || !out.Success {
		t.Fatalf("retry failed: %d %s", status, raw)
	}
	if got := s.readFile("moved-a.txt"); got != "AA" {
		t.Fatalf("moved-a.txt = %q", got)
	}
	if s.exists("b.txt") || s.exists("a.txt") {
		t.Fatalf("retry did not apply the operations")
	}
	s.assertNoTempFolders()
}

// TestBatchConcurrentSameDirectory checks that concurrent batches on the same directory are
// serialized. Each batch moves x.txt to a unique destination then fails, forcing a rollback; a
// non-serialized implementation could let one rollback race another batch's move.
func TestBatchConcurrentSameDirectory(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("x.txt", "X")

	const n = 8
	var wg sync.WaitGroup
	results := make([]struct {
		status int
		out    filesEndpointPatchResponse
		raw    string
	}, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i].status, results[i].out, results[i].raw = s.patchBatch(token, []map[string]string{
				{"operation": "mv", "src": "/x.txt", "dest": fmt.Sprintf("/dest-%d.txt", i)},
				{"operation": "cp", "src": "/x.txt", "dest": "/missing/dead.txt"},
			})
		}(i)
	}
	wg.Wait()

	for i, r := range results {
		if r.status != http.StatusBadRequest {
			t.Fatalf("request %d: expected 400, got %d %s", i, r.status, r.raw)
		}
		if len(r.out.Errors) == 0 || r.out.Errors[0].Index != 1 {
			t.Fatalf("request %d: expected error at index 1, got %s", i, r.raw)
		}
		if _, err := os.Stat(s.path(fmt.Sprintf("dest-%d.txt", i))); !os.IsNotExist(err) {
			t.Fatalf("dest-%d.txt was left behind", i)
		}
	}
	// x.txt must exist exactly once with its original content: every rollback restored it.
	if got := s.readFile("x.txt"); got != "X" {
		t.Fatalf("x.txt = %q", got)
	}
	s.assertNoTempFolders()
}

// TestBatchConcurrentCommitAndRollback mixes a committing batch with rolling-back batches on the
// same source path. Serialization guarantees a committed result is never destroyed by another
// batch's rollback and that no data is lost.
func TestBatchConcurrentCommitAndRollback(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("source.txt", "data")

	var wg sync.WaitGroup
	var commitStatus int
	var commitRaw string
	wg.Add(1)
	go func() {
		defer wg.Done()
		commitStatus, _, commitRaw = s.patchBatch(token, []map[string]string{
			{"operation": "mv", "src": "/source.txt", "dest": "/committed.txt"},
		})
	}()
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.patchBatch(token, []map[string]string{
				{"operation": "mv", "src": "/source.txt", "dest": fmt.Sprintf("/temp-%d.txt", i)},
				{"operation": "cp", "src": "/source.txt", "dest": "/missing/dead.txt"},
			})
		}(i)
	}
	wg.Wait()

	if commitStatus != http.StatusOK {
		t.Fatalf("committing batch failed: %d %s", commitStatus, commitRaw)
	}
	committed := s.exists("committed.txt")
	source := s.exists("source.txt")
	if committed && source {
		t.Fatalf("both committed.txt and source.txt exist: commit was not serialized with rollback")
	}
	if !committed && !source {
		t.Fatalf("neither file exists: data was lost")
	}
	if committed {
		if got := s.readFile("committed.txt"); got != "data" {
			t.Fatalf("committed.txt = %q", got)
		}
	} else if got := s.readFile("source.txt"); got != "data" {
		t.Fatalf("source.txt = %q", got)
	}
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(s.path(fmt.Sprintf("temp-%d.txt", i))); !os.IsNotExist(err) {
			t.Fatalf("temp-%d.txt was left behind", i)
		}
	}
	s.assertNoTempFolders()
}

// TestSingleFilePatchStillWorks ensures the legacy single-operation PATCH entry point keeps
// working after being serialized on the same directory lock as batch transactions.
func TestSingleFilePatchStillWorks(t *testing.T) {
	s := newTestServer(t)
	token := s.login()
	s.writeFile("a.txt", "hello")

	patch := func(body string) (int, string) {
		req, err := http.NewRequest("PATCH", s.server.URL+"/server/test/file", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	status, body := patch(`{"operation":"mv","src":"/a.txt","dest":"/b.txt"}`)
	if status != http.StatusOK {
		t.Fatalf("single mv failed: %d %s", status, body)
	}
	if got := s.readFile("b.txt"); got != "hello" {
		t.Fatalf("b.txt = %q", got)
	}
	status, body = patch(`{"operation":"cp","src":"/b.txt","dest":"/c.txt"}`)
	if status != http.StatusOK {
		t.Fatalf("single cp failed: %d %s", status, body)
	}
	if got := s.readFile("c.txt"); got != "hello" {
		t.Fatalf("c.txt = %q", got)
	}
	// A batch and a single operation must not corrupt each other's results.
	status, out, raw := s.patchBatch(token, []map[string]string{
		{"operation": "rm", "path": "/c.txt"},
	})
	if status != http.StatusOK || !out.Success {
		t.Fatalf("batch after single ops failed: %d %s", status, raw)
	}
	if s.exists("c.txt") {
		t.Fatalf("c.txt should have been removed")
	}
	s.assertNoTempFolders()
}

// checks that it is reported explicitly (not swallowed) and that the temporary folder is
// preserved for recovery.
func TestRollbackFailureSurfacesDiagnostics(t *testing.T) {
	dir := t.TempDir()
	tmpFolder := filepath.Join(dir, ".octyne-transaction-test")
	if err := os.MkdirAll(tmpFolder, 0755); err != nil {
		t.Fatal(err)
	}
	// Simulate an rm: the object was moved into the temporary folder, and its original path
	// is now blocked by a directory, so the rollback rename back must fail.
	original := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(filepath.Join(tmpFolder, "0-victim.txt"), []byte("VICTIM"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(original, 0755); err != nil {
		t.Fatal(err)
	}

	undoLog := []undoStep{{
		operation: "rm", index: 0,
		movedFrom: filepath.Join(tmpFolder, "0-victim.txt"), restoreTo: original,
	}}
	rollbackErrors, rollbackDataAtRisk := rollback(undoLog)
	if len(rollbackErrors) != 1 {
		t.Fatalf("expected one rollback error, got %d", len(rollbackErrors))
	}
	if rollbackErrors[0].Index != 0 || !strings.Contains(rollbackErrors[0].Message, "Failed to roll back") {
		t.Fatalf("unexpected rollback error: %+v", rollbackErrors[0])
	}
	if !rollbackDataAtRisk {
		t.Fatalf("a failed rm undo whose object is only in the temp folder must be flagged")
	}
	// The preserved copy must still be there for manual recovery.
	if _, err := os.Stat(filepath.Join(tmpFolder, "0-victim.txt")); err != nil {
		t.Fatalf("the only copy of the removed object was destroyed: %v", err)
	}
}
