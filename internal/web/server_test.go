package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/config"
	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/giturl"
	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/store"
	"github.com/desynkro/repoherder/internal/web"
)

var csrfPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

type fakeSyncer struct {
	mu         sync.Mutex
	calls      []string
	called     chan string
	lockBusy   bool
	requests   chan string
	requestErr error

	// When lockGate is non-nil, WithRepoLock signals lockEntered and blocks on
	// lockGate before running fn. This drives lock-contention tests without
	// replacing the HTTP server (which would change its port and lose the
	// session cookie).
	lockGate    chan struct{}
	lockEntered chan struct{}
	gateOnce    sync.Once
}

func (f *fakeSyncer) SyncRepo(context.Context, string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "sync")
	f.mu.Unlock()
	if f.called != nil {
		f.called <- "sync"
	}
	return nil
}

func (f *fakeSyncer) RequestSync(id string) error {
	f.mu.Lock()
	busy := f.lockBusy
	requestErr := f.requestErr
	f.mu.Unlock()
	if busy {
		return scheduler.ErrAlreadySyncing
	}
	if requestErr != nil {
		return requestErr
	}
	if f.requests != nil {
		f.requests <- id
	}
	return f.SyncRepo(context.Background(), id)
}

func (f *fakeSyncer) WithRepoLock(_ string, fn func() error) error {
	f.mu.Lock()
	gate := f.lockGate
	entered := f.lockEntered
	busy := f.lockBusy
	if gate == nil && !busy {
		f.lockBusy = true
	}
	f.mu.Unlock()
	if gate != nil {
		f.gateOnce.Do(func() { close(entered) })
		<-gate
		return fn()
	}
	if busy {
		return scheduler.ErrAlreadySyncing
	}
	defer func() {
		f.mu.Lock()
		f.lockBusy = false
		f.mu.Unlock()
	}()
	return fn()
}

func (f *fakeSyncer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeBranches struct {
	list gitops.BranchList
	err  error
}

func (f *fakeBranches) ListBranches(context.Context, string) (gitops.BranchList, error) {
	return f.list, f.err
}

type fakeArchiver struct {
	mu    sync.Mutex
	calls int
	path  string
	data  []byte
	err   error
}

func (f *fakeArchiver) ArchiveZip(_ context.Context, path string, output io.Writer) error {
	f.mu.Lock()
	f.calls++
	f.path = path
	data := f.data
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = output.Write(data)
	return err
}

func (f *fakeArchiver) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type testEnv struct {
	server   *httptest.Server
	client   *http.Client
	store    *store.Store
	syncer   *fakeSyncer
	archive  *fakeArchiver
	branches *fakeBranches
	cfg      config.Config
	handler  http.Handler
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	dir := t.TempDir()
	root := filepath.Join(dir, "repos")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{
		DataDir:       dir,
		Addr:          ":8080",
		Roots:         []config.Root{{Path: root}},
		CheckInterval: 15 * time.Minute,
		GitTimeout:    5 * time.Minute,
		MaxConcurrent: 1,
		AllowedHosts:  []string{"github.com", "www.github.com", "gitlab.com", "www.gitlab.com", "codeberg.org", "www.codeberg.org"},
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSyncer{called: make(chan string, 10)}
	archiver := &fakeArchiver{data: []byte("zipdata")}
	branches := &fakeBranches{list: gitops.BranchList{Default: "main", Names: []string{"dev", "main"}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := web.New(cfg, st, syncer, archiver, branches, logger).Handler()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	return &testEnv{
		server:   server,
		client:   client,
		store:    st,
		syncer:   syncer,
		archive:  archiver,
		branches: branches,
		cfg:      cfg,
		handler:  handler,
	}
}

func (e *testEnv) get(t *testing.T, path string) (int, string) {
	t.Helper()
	response, err := e.client.Get(e.server.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

func (e *testEnv) post(t *testing.T, path string, values url.Values) (int, string) {
	t.Helper()
	response, err := e.client.PostForm(e.server.URL+path, values)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

func extractCSRF(t *testing.T, body string) string {
	t.Helper()
	match := csrfPattern.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("CSRF token not found in page:\n%s", body)
	}
	return match[1]
}

func (e *testEnv) setupAndLogin(t *testing.T) {
	t.Helper()
	status, body := e.get(t, "/setup")
	if status != http.StatusOK {
		t.Fatalf("GET /setup = %d, want 200", status)
	}
	csrf := extractCSRF(t, body)
	status, body = e.post(t, "/setup", url.Values{
		"password": {"correct horse battery staple"},
		"confirm":  {"correct horse battery staple"},
		"csrf":     {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /setup = %d, want login page 200; body:\n%s", status, body)
	}

	csrf = extractCSRF(t, body)
	status, body = e.post(t, "/login", url.Values{
		"password": {"correct horse battery staple"},
		"csrf":     {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /login = %d, want dashboard 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Add a repository") {
		t.Fatalf("dashboard does not contain the add form:\n%s", body)
	}
}

func (e *testEnv) addRepo(t *testing.T, category string) store.Repo {
	t.Helper()
	return e.addRepoURL(t, "https://github.com/owner/repo", category)
}

func (e *testEnv) addRepoURL(t *testing.T, repoURL, category string) store.Repo {
	t.Helper()
	return e.addRepoLayout(t, repoURL, category, false)
}

func (e *testEnv) addRepoLayout(t *testing.T, repoURL, category string, flat bool) store.Repo {
	t.Helper()
	_, body := e.get(t, "/")
	csrf := extractCSRF(t, body)
	values := url.Values{
		"url":      {repoURL},
		"root":     {e.cfg.Roots[0].Path},
		"category": {category},
		"csrf":     {csrf},
	}
	if flat {
		values.Set("flat", "yes")
	}
	status, body := e.post(t, "/repos", values)
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}
	repos := e.store.Repos()
	for _, repo := range repos {
		if repo.URL == repoURL {
			return repo
		}
	}
	t.Fatalf("repository %s was not added", repoURL)
	return store.Repo{}
}

func TestFirstRunRedirectsToSetup(t *testing.T) {
	env := newTestEnv(t)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("GET / = %d, want 303", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/setup" {
		t.Fatalf("Location = %q, want /setup", location)
	}
}

func TestSetupCreatesAdminAndLoginWorks(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	if env.store.AdminHash() == "" {
		t.Fatal("admin password hash was not stored")
	}
}

func TestSetupRejectsShortPassword(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.get(t, "/setup")
	if status != http.StatusOK {
		t.Fatalf("GET /setup = %d", status)
	}
	csrf := extractCSRF(t, body)
	status, body = env.post(t, "/setup", url.Values{
		"password": {"short"},
		"confirm":  {"short"},
		"csrf":     {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /setup = %d, want 200", status)
	}
	if !strings.Contains(strings.ToLower(body), "at least 12") {
		t.Fatalf("short password error missing:\n%s", body)
	}
	if env.store.AdminHash() != "" {
		t.Fatal("short password created an admin")
	}
}

func TestAddRepoRequiresCSRF(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	status, _ := env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
	})
	if status != http.StatusForbidden {
		t.Fatalf("POST /repos without CSRF = %d, want 403", status)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added without CSRF")
	}
}

func TestAddRepoRejectsNonGitHubURL(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":  {"http://example.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want redirected dashboard 200", status)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("invalid repository was added")
	}
	if !strings.Contains(strings.ToLower(body), "https") {
		t.Fatalf("URL error missing from dashboard:\n%s", body)
	}
}

func TestAddRepoRejectsUnknownRoot(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":        {"https://github.com/owner/repo"},
		"root":       {"/not-mounted"},
		"custom_dir": {"yes"},
		"csrf":       {csrf},
	})
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added with an unknown root")
	}
}

func TestAddRepoAddsQueuedRepository(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/owner/repo.git"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if repo.URL != "https://github.com/owner/repo" {
		t.Fatalf("URL = %q", repo.URL)
	}
	if repo.Status != "queued" {
		t.Fatalf("status = %q, want queued", repo.Status)
	}
	wantPath := filepath.Join(env.cfg.Roots[0].Path, "owner", "repo")
	if repo.Path != wantPath {
		t.Fatalf("path = %q, want %q", repo.Path, wantPath)
	}

	select {
	case <-env.syncer.called:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler was not triggered")
	}
}

func TestAddSameRepoOnAnotherBranch(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	add := func(branch string) (int, string) {
		_, body := env.get(t, "/")
		csrf := extractCSRF(t, body)
		values := url.Values{
			"url":  {"https://github.com/owner/repo"},
			"root": {env.cfg.Roots[0].Path},
			"csrf": {csrf},
		}
		if branch != "" {
			values.Set("branch", branch)
		}
		return env.post(t, "/repos", values)
	}

	if status, body := add(""); status != http.StatusOK {
		t.Fatalf("first add = %d; body:\n%s", status, body)
	}
	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	if _, _, err := env.store.Update(repos[0].ID, func(repo *store.Repo) { repo.Branch = "main" }); err != nil {
		t.Fatal(err)
	}

	if status, body := add("dev"); status != http.StatusOK {
		t.Fatalf("branch add = %d; body:\n%s", status, body)
	}
	repos = env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	second := repos[1]
	if second.Folder != "repo-dev" {
		t.Fatalf("folder = %q, want repo-dev", second.Folder)
	}
	wantPath := filepath.Join(env.cfg.Roots[0].Path, "owner", "repo-dev")
	if second.Path != wantPath {
		t.Fatalf("path = %q, want %q", second.Path, wantPath)
	}

	if _, body := add("dev"); len(env.store.Repos()) != 2 {
		t.Fatal("duplicate branch was added")
	} else if !strings.Contains(body, "already tracked on branch dev") {
		t.Fatalf("duplicate branch message is missing; body:\n%s", body)
	}
	if _, body := add(""); len(env.store.Repos()) != 2 {
		t.Fatal("empty branch was added twice")
	} else if !strings.Contains(body, "already tracked") {
		t.Fatalf("duplicate default branch message is missing; body:\n%s", body)
	}

	if status, body := add("feature/foo"); status != http.StatusOK {
		t.Fatalf("slash branch add = %d; body:\n%s", status, body)
	}
	repos = env.store.Repos()
	if len(repos) != 3 {
		t.Fatalf("repos = %d, want 3", len(repos))
	}
	if repos[2].Folder != "repo-feature-foo" {
		t.Fatalf("folder = %q, want repo-feature-foo", repos[2].Folder)
	}

	if _, body := add("feature-foo"); len(env.store.Repos()) != 3 {
		t.Fatal("branch with a colliding folder was added")
	} else if !strings.Contains(body, "already used") {
		t.Fatalf("folder collision message is missing; body:\n%s", body)
	}

	if err := os.MkdirAll(second.Path, 0755); err != nil {
		t.Fatal(err)
	}
	status, _ := env.get(t, "/repos/"+second.ID+"/download")
	if status != http.StatusOK {
		t.Fatalf("GET download = %d, want 200", status)
	}
	if env.archive.path != second.Path {
		t.Fatalf("download path = %q, want %q", env.archive.path, second.Path)
	}
}

func TestBranchPickerShowsBranches(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/branches", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos/branches = %d, want 200; body:\n%s", status, body)
	}
	for _, want := range []string{
		"Browse branches",
		`value="dev"`,
		`value="main"`,
		"(default)",
		`id="add-repository"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("branch picker is missing %q; body:\n%s", want, body)
		}
	}
	if !strings.Contains(body, `value="main" checked`) {
		t.Fatalf("default branch is not checked; body:\n%s", body)
	}
	if strings.Index(body, `value="main"`) > strings.Index(body, `value="dev"`) {
		t.Fatalf("default branch is not listed first; body:\n%s", body)
	}
}

func TestAddSelectedBranches(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.branches.list = gitops.BranchList{Default: "main", Names: []string{"dev", "main", "test"}}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/branches/add", url.Values{
		"url":    {"https://github.com/owner/repo"},
		"root":   {env.cfg.Roots[0].Path},
		"csrf":   {csrf},
		"branch": {"main", "dev"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos/branches/add = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Added 2 branches") {
		t.Fatalf("add summary is missing; body:\n%s", body)
	}

	repos := env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	if repos[0].Branch != "main" || repos[0].Folder != "" {
		t.Fatalf("first branch = %q folder %q, want main and the plain name", repos[0].Branch, repos[0].Folder)
	}
	if repos[1].Branch != "dev" || repos[1].Folder != "repo-dev" {
		t.Fatalf("second branch = %q folder %q, want dev and repo-dev", repos[1].Branch, repos[1].Folder)
	}

	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	status, body = env.post(t, "/repos/branches/add", url.Values{
		"url":    {"https://github.com/owner/repo"},
		"root":   {env.cfg.Roots[0].Path},
		"csrf":   {csrf},
		"branch": {"main", "dev"},
	})
	if status != http.StatusOK {
		t.Fatalf("second add = %d, want 200; body:\n%s", status, body)
	}
	if len(env.store.Repos()) != 2 {
		t.Fatal("already tracked branches were added again")
	}
	if !strings.Contains(body, "Skipped") {
		t.Fatalf("skip summary is missing; body:\n%s", body)
	}

	status, body = env.post(t, "/repos/branches", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos/branches = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, `value="main" checked disabled`) {
		t.Fatalf("tracked branch is not disabled; body:\n%s", body)
	}
	if !strings.Contains(body, "(already tracked)") {
		t.Fatalf("tracked label is missing; body:\n%s", body)
	}
}

func TestAddBranchesOffersReplaceForExistingFolder(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	destination := filepath.Join(env.cfg.Roots[0].Path, "owner", "repo")
	if err := os.MkdirAll(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "old.txt"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	values := url.Values{
		"url":    {"https://github.com/owner/repo"},
		"root":   {env.cfg.Roots[0].Path},
		"csrf":   {csrf},
		"branch": {"main", "dev"},
	}
	status, body := env.post(t, "/repos/branches/add", values)
	if status != http.StatusOK {
		t.Fatalf("POST /repos/branches/add = %d, want picker 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Some folders already exist") {
		t.Fatalf("replace warning is missing; body:\n%s", body)
	}
	if !strings.Contains(body, "Replace folders and add") || !strings.Contains(body, `name="replace" value="yes"`) {
		t.Fatalf("replace action is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `name="keep_backup"`) {
		t.Fatalf("backup option is missing; body:\n%s", body)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added before the replace confirmation")
	}

	values.Set("replace", "yes")
	values.Set("keep_backup", "yes")
	csrf = extractCSRF(t, body)
	values.Set("csrf", csrf)
	status, body = env.post(t, "/repos/branches/add", values)
	if status != http.StatusOK {
		t.Fatalf("POST replace = %d, want dashboard 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	var mainRepo, devRepo store.Repo
	for _, repo := range repos {
		switch repo.Branch {
		case "main":
			mainRepo = repo
		case "dev":
			devRepo = repo
		}
	}
	if !strings.HasPrefix(mainRepo.ReplaceBackup, destination+".bak.") {
		t.Fatalf("replace backup = %q", mainRepo.ReplaceBackup)
	}
	if !mainRepo.ReplaceKeep {
		t.Fatal("replace keep flag is not set")
	}
	if _, err := os.Stat(filepath.Join(mainRepo.ReplaceBackup, "old.txt")); err != nil {
		t.Fatalf("old folder was not kept: %v", err)
	}
	if devRepo.Folder != "repo-dev" {
		t.Fatalf("dev folder = %q, want repo-dev", devRepo.Folder)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("destination still exists after the replace: %v", err)
	}
}

func TestBranchPickerSelectAll(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/branches", url.Values{
		"url":        {"https://github.com/owner/repo"},
		"root":       {env.cfg.Roots[0].Path},
		"csrf":       {csrf},
		"select_all": {"yes"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST select all = %d, want 200; body:\n%s", status, body)
	}
	for _, branch := range []string{"dev", "main"} {
		if !strings.Contains(body, `value="`+branch+`" checked`) {
			t.Fatalf("%s is not checked after select all; body:\n%s", branch, body)
		}
	}
	if !strings.Contains(body, `name="select_all" value="yes"`) {
		t.Fatalf("select all button is missing; body:\n%s", body)
	}
}

func TestAddBranchesRequiresSelection(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/branches/add", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST without branches = %d, want 200; body:\n%s", status, body)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added without selecting a branch")
	}
	if !strings.Contains(body, "Select at least one branch") {
		t.Fatalf("selection message is missing; body:\n%s", body)
	}
}

func TestCustomDirectoryFields(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	for _, want := range []string{
		`id="custom-dir"`,
		`id="custom-dir-fields"`,
		`name="subdir"`,
		"REPOHERDER_HOST_PATH_1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("custom directory form is missing %q", want)
		}
	}
	if strings.Contains(body, "mount it in <code>docker-compose.yml</code>") {
		t.Fatal("old Compose mount instructions are still present")
	}
}

func TestAddRepoCustomDirectory(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	custom := filepath.Join(env.cfg.Roots[0].Path, "Tools", "MyGame")
	if err := os.MkdirAll(custom, 0755); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":        {"https://github.com/owner/repo"},
		"root":       {env.cfg.Roots[0].Path},
		"subdir":     {"MyGame"},
		"category":   {"Tools"},
		"custom_dir": {"yes"},
		"csrf":       {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if repo.Subdir != "MyGame" {
		t.Fatalf("Subdir = %q, want MyGame", repo.Subdir)
	}
	wantPath := filepath.Join(env.cfg.Roots[0].Path, "Tools", "MyGame", "owner", "repo")
	if repo.Path != wantPath {
		t.Fatalf("Path = %q, want %q", repo.Path, wantPath)
	}

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	response, err := env.client.Get(env.server.URL + "/repos/" + repo.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET custom download = %d, want 200", response.StatusCode)
	}
	if env.archive.path != repo.Path {
		t.Fatalf("archive path = %q, want %q", env.archive.path, repo.Path)
	}
}

func TestAddRepoRejectsUnsafeCustomDirectory(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":        {"https://github.com/owner/repo"},
		"root":       {env.cfg.Roots[0].Path},
		"subdir":     {"../escape"},
		"custom_dir": {"yes"},
		"csrf":       {csrf},
	})
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added with an unsafe custom directory")
	}
}

func TestFolderSuggestionsAPI(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	root := env.cfg.Roots[0].Path
	if err := os.MkdirAll(filepath.Join(root, "MyGame", "Mods"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".hidden"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}

	response, err := env.client.Get(env.server.URL + "/api/folders?root=" + url.QueryEscape(root))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET folders = %d, want 200", response.StatusCode)
	}
	var payload struct {
		Folders []string `json:"folders"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"MyGame": true, "MyGame/Mods": true}
	if len(payload.Folders) != len(want) {
		t.Fatalf("folders = %v, want %v", payload.Folders, want)
	}
	for _, folder := range payload.Folders {
		if !want[folder] {
			t.Fatalf("unexpected folder %q", folder)
		}
	}
}

func TestFolderSuggestionsRequiresAuth(t *testing.T) {
	env := newTestEnv(t)
	response, err := env.client.Get(env.server.URL + "/api/folders?root=" + url.QueryEscape(env.cfg.Roots[0].Path))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET folders = %d, want 401", response.StatusCode)
	}
}

func TestAddRepoFlatLayout(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	if !strings.Contains(body, `name="flat"`) || !strings.Contains(body, "skip the owner folder") {
		t.Fatal("flat layout checkbox is missing")
	}

	repo := env.addRepoLayout(t, "https://github.com/owner/repo", "", true)
	if !repo.Flat {
		t.Fatal("Flat = false, want true")
	}
	if repo.Path != filepath.Join(env.cfg.Roots[0].Path, "repo") {
		t.Fatalf("Path = %q, want flat repo path", repo.Path)
	}
}

func TestAddRepoFlatWithCategory(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	repo := env.addRepoLayout(t, "https://github.com/owner/repo", "Tools", true)
	if repo.Path != filepath.Join(env.cfg.Roots[0].Path, "Tools", "repo") {
		t.Fatalf("Path = %q, want category/repo", repo.Path)
	}
}

func TestAddRepoFlatRejectsNameCollision(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	env.addRepoLayout(t, "https://github.com/alpha/repo", "", true)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/beta/repo"},
		"root": {env.cfg.Roots[0].Path},
		"flat": {"yes"},
		"csrf": {csrf},
	})

	if len(env.store.Repos()) != 1 {
		t.Fatalf("repos = %d, want 1 after a flat path collision", len(env.store.Repos()))
	}
}

func TestAddRepoGitLabNestedGroup(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":  {"https://gitlab.com/group/subgroup/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if repo.Host != "gitlab.com" {
		t.Fatalf("Host = %q, want gitlab.com", repo.Host)
	}
	if repo.Owner != "group/subgroup" {
		t.Fatalf("Owner = %q, want group/subgroup", repo.Owner)
	}
	if want := filepath.Join(env.cfg.Roots[0].Path, "group", "subgroup", "repo"); repo.Path != want {
		t.Fatalf("Path = %q, want %q", repo.Path, want)
	}
}

func TestAddRepoIncludeHostFolder(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	if !strings.Contains(body, `name="include_host"`) {
		t.Fatal("include host folder checkbox is missing")
	}
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":          {"https://codeberg.org/owner/repo"},
		"root":         {env.cfg.Roots[0].Path},
		"category":     {"Tools"},
		"include_host": {"yes"},
		"csrf":         {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	repo := env.store.Repos()[0]
	if !repo.IncludeHost {
		t.Fatal("IncludeHost = false, want true")
	}
	want := filepath.Join(env.cfg.Roots[0].Path, "Tools", "codeberg.org", "owner", "repo")
	if repo.Path != want {
		t.Fatalf("Path = %q, want %q", repo.Path, want)
	}

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	response, err := env.client.Get(env.server.URL + "/repos/" + repo.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET host-folder download = %d, want 200", response.StatusCode)
	}
	if env.archive.path != repo.Path {
		t.Fatalf("archive path = %q, want %q", env.archive.path, repo.Path)
	}
}

func TestAddRepoRejectsPathCollisionAcrossHosts(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	env.addRepoURL(t, "https://github.com/owner/repo", "")
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":  {"https://gitlab.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})

	if len(env.store.Repos()) != 1 {
		t.Fatalf("repos = %d, want 1 after a cross-host path collision", len(env.store.Repos()))
	}
}

func TestAddRepoHostFolderAllowsSameNameAcrossHosts(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":          {"https://github.com/owner/repo"},
		"root":         {env.cfg.Roots[0].Path},
		"include_host": {"yes"},
		"csrf":         {csrf},
	})
	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":          {"https://gitlab.com/owner/repo"},
		"root":         {env.cfg.Roots[0].Path},
		"include_host": {"yes"},
		"csrf":         {csrf},
	})

	repos := env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	want := map[string]bool{
		filepath.Join(env.cfg.Roots[0].Path, "github.com", "owner", "repo"): true,
		filepath.Join(env.cfg.Roots[0].Path, "gitlab.com", "owner", "repo"): true,
	}
	for _, repo := range repos {
		if !want[repo.Path] {
			t.Fatalf("unexpected path %q", repo.Path)
		}
	}
}

func TestHostsRequiresAuth(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.client = &http.Client{}

	response, err := env.client.Get(env.server.URL + "/hosts")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /hosts = %d, want the login page", response.StatusCode)
	}
	if location := response.Request.URL.Path; location != "/login" {
		t.Fatalf("redirected to %q, want /login", location)
	}
}

func TestHostsPageShowsBuiltIns(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	status, body := env.get(t, "/hosts")
	if status != http.StatusOK {
		t.Fatalf("GET /hosts = %d, want 200", status)
	}
	for _, want := range []string{"github.com", "gitlab.com", "codeberg.org", `name="trust"`, "Only add a server you control"} {
		if !strings.Contains(body, want) {
			t.Fatalf("hosts page is missing %q", want)
		}
	}
}

func TestAddCustomHostAllowsRepository(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	restore := giturl.SetLookupIPForTest(func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	})
	defer restore()

	_, body := env.get(t, "/hosts")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/hosts", url.Values{
		"host":  {"git.example.com"},
		"trust": {"yes"},
		"csrf":  {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /hosts = %d, want 200; body:\n%s", status, body)
	}
	if hosts := env.store.CustomHosts(); len(hosts) != 1 || hosts[0] != "git.example.com" {
		t.Fatalf("CustomHosts = %v", hosts)
	}

	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":  {"https://git.example.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if len(env.store.Repos()) != 1 {
		t.Fatal("repository on a custom host was not added")
	}
}

func TestAddCustomHostRequiresTrust(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/hosts")
	csrf := extractCSRF(t, body)
	env.post(t, "/hosts", url.Values{
		"host": {"git.example.com"},
		"csrf": {csrf},
	})
	if len(env.store.CustomHosts()) != 0 {
		t.Fatal("host was added without the trust checkbox")
	}
}

func TestAddCustomHostRejectsBuiltIn(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/hosts")
	csrf := extractCSRF(t, body)
	env.post(t, "/hosts", url.Values{
		"host":  {"gitlab.com"},
		"trust": {"yes"},
		"csrf":  {csrf},
	})
	if len(env.store.CustomHosts()) != 0 {
		t.Fatal("built-in host was stored as a custom host")
	}
}

func TestRemoveCustomHost(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	restore := giturl.SetLookupIPForTest(func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	})
	defer restore()

	if err := env.store.AddCustomHost("git.example.com"); err != nil {
		t.Fatal(err)
	}
	_, body := env.get(t, "/hosts")
	csrf := extractCSRF(t, body)
	// The page has several forms; take the CSRF from the remove form.
	env.post(t, "/hosts/remove", url.Values{
		"host": {"git.example.com"},
		"csrf": {csrf},
	})
	if len(env.store.CustomHosts()) != 0 {
		t.Fatalf("CustomHosts = %v, want empty", env.store.CustomHosts())
	}
}

func TestAddRepoWithCategory(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/repo"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"Tools"},
		"csrf":     {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if repo.Category != "Tools" {
		t.Fatalf("Category = %q, want Tools", repo.Category)
	}
	wantPath := filepath.Join(env.cfg.Roots[0].Path, "Tools", "owner", "repo")
	if repo.Path != wantPath {
		t.Fatalf("Path = %q, want %q", repo.Path, wantPath)
	}
}

func TestAddRepoReusesCategorySpelling(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/first"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"Tools"},
		"csrf":     {csrf},
	})
	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/second"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"tools"},
		"csrf":     {csrf},
	})

	repos := env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	for _, repo := range repos {
		if repo.Category != "Tools" {
			t.Fatalf("Category = %q, want canonical Tools", repo.Category)
		}
	}
}

func TestAddRepoRejectsUnsafeCategory(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/repo"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"../escape"},
		"csrf":     {csrf},
	})
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added with an unsafe category")
	}
}

func TestDashboardShowsCategorySuggestionsAndBadge(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/repo"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"Tools"},
		"csrf":     {csrf},
	})

	_, body = env.get(t, "/")
	if !strings.Contains(body, `list="category-list"`) {
		t.Fatal("add form does not use the category datalist")
	}
	if !strings.Contains(body, `<option value="Tools">`) {
		t.Fatal("category suggestion is missing")
	}
	if !strings.Contains(body, `class="repo-category"`) {
		t.Fatal("category badge is missing")
	}
}

func TestAddRepoOffersReplaceForExistingDestination(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	destination := filepath.Join(env.cfg.Roots[0].Path, "owner", "repo")
	if err := os.MkdirAll(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "keep.txt"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want replace confirmation 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "A folder already exists") {
		t.Fatalf("replace confirmation is missing; body:\n%s", body)
	}
	if !strings.Contains(body, "cannot be undone!") {
		t.Fatalf("destructive warning is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `class="modal-backdrop"`) || !strings.Contains(body, `id="add-repository"`) {
		t.Fatalf("warning is not an overlay over the dashboard; body:\n%s", body)
	}
	if !strings.Contains(body, `name="keep_backup" value="yes" checked`) {
		t.Fatalf("backup checkbox is not checked by default; body:\n%s", body)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was added before the replace confirmation")
	}

	csrf = extractCSRF(t, body)
	status, body = env.post(t, "/repos/replace", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos/replace = %d, want dashboard 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if !strings.HasPrefix(repo.ReplaceBackup, destination+".bak.") {
		t.Fatalf("replace backup = %q, want a timestamped .bak name", repo.ReplaceBackup)
	}
	if repo.ReplaceKeep {
		t.Fatal("replace keep flag is set without ticking the backup box")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("destination still exists after the replace started: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo.ReplaceBackup, "keep.txt")); err != nil {
		t.Fatalf("old folder was not kept in the backup: %v", err)
	}
}

func TestReplaceKeepsBackupWhenRequested(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	destination := filepath.Join(env.cfg.Roots[0].Path, "owner", "kept")
	if err := os.MkdirAll(destination, 0755); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/owner/kept"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos = %d, want 200; body:\n%s", status, body)
	}

	csrf = extractCSRF(t, body)
	status, body = env.post(t, "/repos/replace", url.Values{
		"url":         {"https://github.com/owner/kept"},
		"root":        {env.cfg.Roots[0].Path},
		"keep_backup": {"yes"},
		"csrf":        {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /repos/replace = %d, want dashboard 200; body:\n%s", status, body)
	}

	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatalf("repos = %d, want 1", len(repos))
	}
	repo := repos[0]
	if !repo.ReplaceKeep {
		t.Fatal("replace keep flag is not set")
	}
	if !strings.HasPrefix(repo.ReplaceBackup, destination+".bak.") {
		t.Fatalf("replace backup = %q, want a timestamped .bak name", repo.ReplaceBackup)
	}
	if _, err := os.Stat(repo.ReplaceBackup); err != nil {
		t.Fatalf("backup folder is missing: %v", err)
	}
}

func TestPauseRepository(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":  {"https://github.com/owner/repo"},
		"root": {env.cfg.Roots[0].Path},
		"csrf": {csrf},
	})
	repos := env.store.Repos()
	if len(repos) != 1 {
		t.Fatal("repository was not added")
	}

	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos/"+repos[0].ID+"/pause", url.Values{"csrf": {csrf}})

	got, _ := env.store.Repo(repos[0].ID)
	if !got.Paused {
		t.Fatal("repository was not paused")
	}
}

func TestHelpPageAndHeaderLink(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, dashboard := env.get(t, "/")
	if !strings.Contains(dashboard, `href="/help"`) {
		t.Fatal("dashboard does not link to the help page")
	}
	if !strings.Contains(dashboard, "Change password") {
		t.Fatal("dashboard does not link to the password page")
	}
	if !strings.Contains(dashboard, "Herd overview") {
		t.Fatal("dashboard overview is missing")
	}

	status, body := env.get(t, "/help")
	if status != http.StatusOK {
		t.Fatalf("GET /help = %d, want 200", status)
	}
	if !strings.Contains(body, "How to use") || !strings.Contains(body, "Categories") {
		t.Fatalf("help page is missing its content:\n%s", body)
	}
}

func TestAddButtonOpensBranchPicker(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	if strings.Contains(body, `id="select-branches"`) {
		t.Fatal("the separate branch picker button should be gone")
	}
	if strings.Contains(body, `id="repo-branch"`) {
		t.Fatal("the branch text field should be gone")
	}
	if !strings.Contains(body, `formaction="/repos/branches"`) {
		t.Fatal("the add button does not open the branch picker")
	}
	url := strings.Index(body, `id="repo-url"`)
	category := strings.Index(body, `id="repo-category"`)
	add := strings.Index(body, `formaction="/repos/branches"`)
	if url < 0 || category < 0 || add < 0 || !(url < category && category < add) {
		t.Fatal("add form is not in URL, category, add order")
	}
	if !strings.Contains(body, "Optional folder between the clone root") {
		t.Fatal("category tooltip is missing")
	}
}

func TestEditOverlayShowsSettings(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	env.waitForSync(t)

	status, body := env.get(t, "/?edit="+repo.ID)
	if status != http.StatusOK {
		t.Fatalf("GET edit overlay = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Edit repository") {
		t.Fatalf("edit heading is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `action="/repos/`+repo.ID+`/edit"`) {
		t.Fatalf("edit form is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `value="Tools"`) {
		t.Fatalf("category is not prefilled; body:\n%s", body)
	}
	if !strings.Contains(body, "/?edit="+repo.ID) {
		t.Fatalf("edit row action is missing; body:\n%s", body)
	}
}

func TestEditMovesCheckout(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	before := env.syncer.count()

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/edit", url.Values{
		"csrf":     {csrf},
		"category": {"Tools"},
		"subdir":   {"MyGame"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST edit = %d, want 200; body:\n%s", status, body)
	}

	want := filepath.Join(env.cfg.Roots[0].Path, "Tools", "MyGame", "owner", "repo")
	got, _ := env.store.Repo(repo.ID)
	if got.Category != "Tools" {
		t.Fatalf("category = %q, want Tools", got.Category)
	}
	if got.Path != want {
		t.Fatalf("path = %q, want %q", got.Path, want)
	}
	if _, err := os.Stat(repo.Path); !os.IsNotExist(err) {
		t.Fatalf("old checkout still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(want, "keep.txt")); err != nil {
		t.Fatalf("checkout was not moved: %v", err)
	}
	if env.syncer.count() != before {
		t.Fatal("editing the layout triggered a sync")
	}
}

func TestEditRefusesExistingDestination(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(env.cfg.Roots[0].Path, "Tools", "owner", "repo")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/edit", url.Values{
		"csrf":     {csrf},
		"category": {"Tools"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST edit = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "destination already exists") {
		t.Fatalf("refusal is missing; body:\n%s", body)
	}
	got, _ := env.store.Repo(repo.ID)
	if got.Path != repo.Path || got.Category != "" {
		t.Fatalf("repository changed after a refused move: %+v", got)
	}
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("old checkout was moved: %v", err)
	}
}

func TestRepositoryActionsReserveRepairSlot(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	_, body := env.get(t, "/")
	if !strings.Contains(body, `class="icon-slot"`) {
		t.Fatal("non-diverged row does not reserve the repair slot")
	}
	syncAction := strings.Index(body, "/repos/"+repo.ID+"/sync")
	if slot := strings.Index(body, `class="icon-slot"`); slot < 0 || syncAction < 0 || slot > syncAction {
		t.Fatal("repair slot is not before the sync action")
	}
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Status = "diverged"
	}); err != nil {
		t.Fatal(err)
	}
	_, body = env.get(t, "/")
	repair := strings.Index(body, `title="Repair diverged checkout"`)
	if repair < 0 {
		t.Fatal("diverged row does not show the repair action")
	}
	if strings.Contains(body, `class="icon-slot"`) {
		t.Fatal("diverged row still renders the placeholder")
	}
	if syncAction := strings.Index(body, "/repos/"+repo.ID+"/sync"); syncAction < 0 || repair > syncAction {
		t.Fatal("repair action is not before the sync action")
	}
}

func TestRepairShowsConfirmation(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Status = "diverged"
	}); err != nil {
		t.Fatal(err)
	}

	status, body := env.get(t, "/?repair="+repo.ID)
	if status != http.StatusOK {
		t.Fatalf("GET repair overlay = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Repair owner/repo") {
		t.Fatalf("repair heading is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `action="/repos/`+repo.ID+`/repair"`) {
		t.Fatalf("repair form is missing; body:\n%s", body)
	}
	if !strings.Contains(body, `name="keep_backup"`) {
		t.Fatalf("repair backup option is missing; body:\n%s", body)
	}
	if !strings.Contains(body, "/?repair="+repo.ID) {
		t.Fatalf("repair row action is missing; body:\n%s", body)
	}
}

func TestRepairMovesCheckoutAndQueuesClone(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Status = "diverged"
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "local.txt"), []byte("local"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/repair", url.Values{
		"csrf":        {csrf},
		"keep_backup": {"yes"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST repair = %d, want 200; body:\n%s", status, body)
	}
	env.waitForSync(t)

	got, _ := env.store.Repo(repo.ID)
	if got.Status != "queued" {
		t.Fatalf("status = %q, want queued", got.Status)
	}
	if !strings.HasPrefix(got.ReplaceBackup, repo.Path+".bak.") {
		t.Fatalf("repair backup = %q", got.ReplaceBackup)
	}
	if !got.ReplaceKeep {
		t.Fatal("repair backup is not kept")
	}
	if _, err := os.Stat(repo.Path); !os.IsNotExist(err) {
		t.Fatalf("old checkout still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(got.ReplaceBackup, "local.txt")); err != nil {
		t.Fatalf("old checkout was not kept: %v", err)
	}
}

func TestRepairRejectsNonDivergedRepository(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/repair", url.Values{
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST repair = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "not diverged") {
		t.Fatalf("repair refusal is missing; body:\n%s", body)
	}
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("checkout was moved: %v", err)
	}
}

func TestDeletePageShowsDeleteOption(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	status, body := env.get(t, "/repos/"+repo.ID+"/delete")
	if status != http.StatusOK {
		t.Fatalf("GET delete page = %d, want 200", status)
	}
	if !strings.Contains(body, `name="delete_files"`) {
		t.Fatal("delete confirmation does not offer to delete the local checkout")
	}
	if !strings.Contains(body, `class="modal-backdrop"`) || !strings.Contains(body, `id="add-repository"`) {
		t.Fatal("delete confirmation is not an overlay over the dashboard")
	}
	if !strings.Contains(body, "cannot be undone!") {
		t.Fatal("delete warning is missing")
	}
	if !strings.Contains(body, "/?delete="+repo.ID) {
		t.Fatal("repository row does not link to the delete overlay")
	}
}

func TestDeleteRepoKeepsFilesByDefault(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/delete", url.Values{"csrf": {csrf}})
	if status != http.StatusOK {
		t.Fatalf("POST delete = %d, want 200; body:\n%s", status, body)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was not removed from state")
	}
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("checkout was deleted without the checkbox: %v", err)
	}
}

func TestDeleteRepoDeletesFilesWhenRequested(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")

	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "delete.txt"), []byte("delete"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/delete", url.Values{
		"csrf":         {csrf},
		"delete_files": {"yes"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST delete = %d, want 200; body:\n%s", status, body)
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was not removed from state")
	}
	if _, err := os.Stat(repo.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkout still exists: %v", err)
	}
}

func TestDeleteRepoRefusesMismatchedPath(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")

	outside := t.TempDir()
	outsidePath := filepath.Join(outside, "repo")
	if err := os.MkdirAll(outsidePath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsidePath, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Path = outsidePath
	}); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos/"+repo.ID+"/delete", url.Values{
		"csrf":         {csrf},
		"delete_files": {"yes"},
	})
	if _, ok := env.store.Repo(repo.ID); !ok {
		t.Fatal("repository was removed despite a refused path")
	}
	if _, err := os.Stat(filepath.Join(outsidePath, "keep.txt")); err != nil {
		t.Fatalf("outside directory was deleted: %v", err)
	}
}

func TestDeleteRepoRefusesSymlinkCheckout(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")

	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(repo.Path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, repo.Path); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos/"+repo.ID+"/delete", url.Values{
		"csrf":         {csrf},
		"delete_files": {"yes"},
	})
	if _, ok := env.store.Repo(repo.ID); !ok {
		t.Fatal("repository was removed despite a symlink checkout")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target was deleted: %v", err)
	}
}

func TestDashboardSortAndCompactPreferences(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.addRepo(t, "Tools")

	status, body := env.get(t, "/?sort=name&view=compact")
	if status != http.StatusOK {
		t.Fatalf("GET compact dashboard = %d, want 200", status)
	}
	if !strings.Contains(body, "repo-list-compact") {
		t.Fatal("compact view class is missing")
	}
	if !strings.Contains(body, `value="name" selected`) {
		t.Fatal("name sort is not selected")
	}

	status, body = env.get(t, "/")
	if status != http.StatusOK {
		t.Fatalf("GET dashboard = %d, want 200", status)
	}
	if !strings.Contains(body, "repo-list-compact") {
		t.Fatal("compact preference did not persist in the cookie")
	}

	response, err := env.client.Get(env.server.URL + "/api/repos")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var payload struct {
		HTML string `json:"html"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.HTML, "repo-list-compact") {
		t.Fatal("fragment did not keep the compact preference")
	}
}

func TestRepoFragmentSavesPreferences(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.addRepo(t, "Tools")

	response, err := env.client.Get(env.server.URL + "/api/repos?sort=name&view=compact")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()

	_, body := env.get(t, "/")
	if !strings.Contains(body, "repo-list-compact") {
		t.Fatal("API query did not save the compact view")
	}
	if !strings.Contains(body, `value="name" selected`) {
		t.Fatal("API query did not save the name sort")
	}
}

func TestDashboardSearch(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.addRepoURL(t, "https://github.com/alpha/needle", "Tools")
	env.addRepoURL(t, "https://github.com/beta/other", "Media")

	status, body := env.get(t, "/?q=needle")
	if status != http.StatusOK {
		t.Fatalf("GET search = %d, want 200", status)
	}
	if !strings.Contains(body, "alpha/needle") {
		t.Fatal("matching repository is missing from search results")
	}
	if strings.Contains(body, "beta/other") {
		t.Fatal("non-matching repository appears in search results")
	}

	_, body = env.get(t, "/?q=does-not-exist")
	if !strings.Contains(body, "No matches for") {
		t.Fatal("empty search state is missing")
	}

	response, err := env.client.Get(env.server.URL + "/api/repos?q=needle")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var payload struct {
		HTML string `json:"html"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.HTML, "alpha/needle") || strings.Contains(payload.HTML, "beta/other") {
		t.Fatalf("fragment search results are wrong:\n%s", payload.HTML)
	}
}

func TestRepoFragmentIncludesDashboardSummary(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Status = "ok"
		current.LastUpdatedAt = time.Now().UTC()
		current.LastCommit = "abc1234567890abcdef1234567890abcdef12345"
	}); err != nil {
		t.Fatal(err)
	}

	response, err := env.client.Get(env.server.URL + "/api/repos")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	var payload struct {
		Count      int    `json:"count"`
		HTML       string `json:"html"`
		StatsHTML  string `json:"stats_html"`
		HealthHTML string `json:"health_html"`
		RecentHTML string `json:"recent_html"`
		Summary    string `json:"summary"`
		RepoTotal  int    `json:"repo_total"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.RepoTotal != 1 {
		t.Fatalf("repo_total = %d, want 1", payload.RepoTotal)
	}
	for name, value := range map[string]string{
		"repo list": payload.HTML,
		"stats":     payload.StatsHTML,
		"health":    payload.HealthHTML,
		"recent":    payload.RecentHTML,
	} {
		if strings.TrimSpace(value) == "" {
			t.Fatalf("%s fragment is empty", name)
		}
	}
	if !strings.Contains(payload.StatsHTML, "Tracked") {
		t.Fatal("stats fragment is missing the stat cards")
	}
	if !strings.Contains(payload.HealthHTML, "Herd health") {
		t.Fatal("health fragment is missing the panel")
	}
	if !strings.Contains(payload.RecentHTML, "Recently updated") {
		t.Fatal("recent fragment is missing the panel")
	}
	if !strings.Contains(payload.Summary, "tracked") {
		t.Fatalf("summary = %q", payload.Summary)
	}
}

func TestDefaultThemeIsDark(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	if !strings.Contains(body, `data-theme="dark"`) {
		t.Fatal("dark theme is not the default")
	}
	if !strings.Contains(body, "Switch to light theme") {
		t.Fatal("theme button does not offer light mode")
	}
	if got := strings.Count(body, `action="/theme"`); got != 1 {
		t.Fatalf("theme forms = %d, want 1", got)
	}
}

func TestThemeToggleOnLogin(t *testing.T) {
	env := newTestEnv(t)

	_, body := env.get(t, "/setup")
	csrf := extractCSRF(t, body)
	env.post(t, "/setup", url.Values{
		"password": {"correct horse battery staple"},
		"confirm":  {"correct horse battery staple"},
		"csrf":     {csrf},
	})

	_, body = env.get(t, "/login")
	if !strings.Contains(body, `data-theme="dark"`) {
		t.Fatal("login page is not dark by default")
	}
	csrf = extractCSRF(t, body)
	status, body := env.post(t, "/theme", url.Values{
		"csrf":      {csrf},
		"theme":     {"light"},
		"return_to": {"/login"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /theme = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, `data-theme="light"`) {
		t.Fatal("light theme was not applied to the login page")
	}
	if !strings.Contains(body, "Switch to dark theme") {
		t.Fatal("theme button does not offer dark mode")
	}
}

func TestThemeRejectsSystem(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, _ := env.post(t, "/theme", url.Values{
		"csrf":  {csrf},
		"theme": {"system"},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("POST /theme system = %d, want 400", status)
	}
}

func TestThemeCookieOnDashboard(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/theme", url.Values{
		"csrf":      {csrf},
		"theme":     {"light"},
		"return_to": {"/"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /theme = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, `data-theme="light"`) {
		t.Fatal("light theme was not applied to the dashboard")
	}
	if !strings.Contains(body, "Switch to dark theme") {
		t.Fatal("theme button does not offer dark mode")
	}
}

func TestFlashToastAppearsOnce(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/repos/"+repo.ID+"/pause", url.Values{
		"csrf": {csrf},
	})
	if status != http.StatusOK {
		t.Fatalf("POST pause = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Repository paused.") {
		t.Fatal("flash message is missing after the redirect")
	}

	_, body = env.get(t, "/")
	if strings.Contains(body, "Repository paused.") {
		t.Fatal("flash message repeated after a second page load")
	}
}

func TestExpiredSessionShowsLoginNotice(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	serverURL, err := url.Parse(env.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	env.client.Jar.SetCookies(serverURL, []*http.Cookie{{
		Name:  "repoherder_session",
		Value: "expired",
		Path:  "/",
	}})

	status, body := env.get(t, "/")
	if status != http.StatusOK {
		t.Fatalf("GET / with expired session = %d, want login 200", status)
	}
	if !strings.Contains(body, "Your session expired") {
		t.Fatalf("session notice is missing; body:\n%s", body)
	}
}

func TestPasswordPageAndChange(t *testing.T) {
	const oldPassword = "correct horse battery staple"
	const newPassword = "a different long password"

	env := newTestEnv(t)
	env.setupAndLogin(t)

	status, body := env.get(t, "/password")
	if status != http.StatusOK {
		t.Fatalf("GET /password = %d, want 200", status)
	}
	if !strings.Contains(body, "Change password") {
		t.Fatal("password page is missing its form")
	}
	csrf := extractCSRF(t, body)

	status, body = env.post(t, "/password", url.Values{
		"csrf":    {csrf},
		"current": {oldPassword},
		"new":     {newPassword},
		"confirm": {newPassword},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /password = %d, want 200; body:\n%s", status, body)
	}
	if !strings.Contains(body, "Password changed") {
		t.Fatal("password change confirmation is missing")
	}
	if !web.VerifyPassword(env.store.AdminHash(), newPassword) {
		t.Fatal("new password was not stored")
	}

	// A separate browser can no longer use the old password and can use the new one.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	other := &http.Client{Jar: jar}
	response, err := other.Get(env.server.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ := io.ReadAll(response.Body)
	response.Body.Close()
	csrf = extractCSRF(t, string(loginBody))

	response, err = other.PostForm(env.server.URL+"/login", url.Values{
		"csrf":     {csrf},
		"password": {oldPassword},
	})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password login = %d, want 401", response.StatusCode)
	}

	response, err = other.Get(env.server.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ = io.ReadAll(response.Body)
	response.Body.Close()
	csrf = extractCSRF(t, string(loginBody))

	response, err = other.PostForm(env.server.URL+"/login", url.Values{
		"csrf":     {csrf},
		"password": {newPassword},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("new password login = %d, want 200", response.StatusCode)
	}
}

func TestChangePasswordRejectsWrongCurrent(t *testing.T) {
	const oldPassword = "correct horse battery staple"

	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/password")
	csrf := extractCSRF(t, body)
	status, body := env.post(t, "/password", url.Values{
		"csrf":    {csrf},
		"current": {"wrong password"},
		"new":     {"another long password"},
		"confirm": {"another long password"},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("POST /password = %d, want 401", status)
	}
	if !strings.Contains(body, "Current password is incorrect") {
		t.Fatal("wrong-password error is missing")
	}
	if !web.VerifyPassword(env.store.AdminHash(), oldPassword) {
		t.Fatal("old password no longer works")
	}
}

func (e *testEnv) waitForSync(t *testing.T) {
	t.Helper()
	select {
	case <-e.syncer.called:
	case <-time.After(2 * time.Second):
		t.Fatal("sync was not triggered")
	}
}

func TestDashboardShowsLastSyncedTimestamp(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	checked := time.Date(2026, 12, 2, 12, 34, 56, 0, time.UTC)
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.LastUpdatedAt = checked
		current.LastCommitAt = checked
	}); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	if !strings.Contains(body, "Last synced") {
		t.Fatal("last synced label is missing")
	}
	if !strings.Contains(body, "Last commit") {
		t.Fatal("last commit label is missing")
	}
	if !strings.Contains(body, "Dec") {
		t.Fatal("timestamp is missing")
	}
	if !strings.Contains(body, `datetime="2026-12-02T12:34:56Z"`) {
		t.Fatal("machine-readable commit timestamp is missing")
	}
	if !strings.Contains(body, "Checks every 15m") {
		t.Fatal("check interval note is missing")
	}
}

func TestSyncAllButtonAndAction(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	env.addRepoURL(t, "https://github.com/owner/one", "")
	env.waitForSync(t)
	env.addRepoURL(t, "https://github.com/owner/two", "")
	env.waitForSync(t)

	_, body := env.get(t, "/")
	if !strings.Contains(body, "/repos/sync-all") {
		t.Fatal("Sync all button is missing")
	}
	syncAll := strings.Index(body, "/repos/sync-all")
	refresh := strings.Index(body, `id="refresh-repos"`)
	repoList := strings.Index(body, `id="repo-list"`)
	if syncAll < 0 || refresh < 0 || repoList < 0 || !(syncAll < refresh && refresh < repoList) {
		t.Fatal("Sync all is not to the left of Refresh in the repository panel")
	}
	if !strings.Contains(body, "M20.5 12a8.5 8.5 0 0 1-14.6 6") {
		t.Fatal("Refresh icon is missing")
	}
	if strings.Contains(body, `href="/#add-repository"`) {
		t.Fatal("the topbar Add repository shortcut is still present")
	}
	csrf := extractCSRF(t, body)

	repos := env.store.Repos()
	if len(repos) != 2 {
		t.Fatalf("repos = %d, want 2", len(repos))
	}
	if _, _, err := env.store.Update(repos[0].ID, func(current *store.Repo) {
		current.Paused = true
	}); err != nil {
		t.Fatal(err)
	}
	before := env.syncer.count()

	env.post(t, "/repos/sync-all", url.Values{"csrf": {csrf}})
	env.waitForSync(t)

	if got := env.syncer.count(); got != before+1 {
		t.Fatalf("sync calls = %d, want %d (paused repo should be skipped)", got, before+1)
	}
}

func TestDownloadAcceptsLegacySubdirLayout(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	legacy := filepath.Join(env.cfg.Roots[0].Path, "MyGame", "Tools", "owner", "repo")
	if err := os.MkdirAll(legacy, 0755); err != nil {
		t.Fatal(err)
	}
	repo := store.Repo{
		ID:       "legacy",
		URL:      "https://github.com/owner/repo",
		Host:     "github.com",
		Owner:    "owner",
		Name:     "repo",
		Category: "Tools",
		Subdir:   "MyGame",
		Root:     env.cfg.Roots[0].Path,
		Path:     legacy,
		Status:   "ok",
	}
	if err := env.store.Add(repo); err != nil {
		t.Fatal(err)
	}

	status, _ := env.get(t, "/repos/legacy/download")
	if status != http.StatusOK {
		t.Fatalf("GET legacy download = %d, want 200", status)
	}
	if env.archive.path != legacy {
		t.Fatalf("download path = %q, want %q", env.archive.path, legacy)
	}
}

func TestDownloadButton(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	_, body := env.get(t, "/")
	if !strings.Contains(body, "/repos/"+repo.ID+"/download") {
		t.Fatal("download link is missing")
	}
	if !strings.Contains(body, "repo-download") || !strings.Contains(body, `aria-label="Download ZIP"`) {
		t.Fatal("download link is not an accessible icon")
	}
}

func TestDownloadRepo(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}

	response, err := env.client.Get(env.server.URL + "/repos/" + repo.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}

	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET download = %d, want 200", response.StatusCode)
	}
	if response.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("Content-Type = %q, want application/zip", response.Header.Get("Content-Type"))
	}
	if !strings.Contains(response.Header.Get("Content-Disposition"), `filename="owner-repo.zip"`) {
		t.Fatalf("Content-Disposition = %q", response.Header.Get("Content-Disposition"))
	}
	if string(body) != "zipdata" {
		t.Fatalf("body = %q, want zipdata", body)
	}
	if env.archive.count() != 1 {
		t.Fatalf("archive calls = %d, want 1", env.archive.count())
	}
	if env.archive.path != repo.Path {
		t.Fatalf("archive path = %q, want %q", env.archive.path, repo.Path)
	}
}

func TestDownloadFlatRepo(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepoLayout(t, "https://github.com/owner/repo", "Tools", true)
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}

	response, err := env.client.Get(env.server.URL + "/repos/" + repo.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET flat download = %d, want 200", response.StatusCode)
	}
	if env.archive.path != repo.Path {
		t.Fatalf("archive path = %q, want %q", env.archive.path, repo.Path)
	}
}

func TestDownloadRequiresAuth(t *testing.T) {
	env := newTestEnv(t)
	request := httptest.NewRequest(http.MethodGet, "/repos/abc/download", nil)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("GET download without login = %d, want 303", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/login" {
		t.Fatalf("Location = %q, want /login", location)
	}
}

func TestDownloadRejectsMismatchedPath(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")

	outside := t.TempDir()
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Path = outside
	}); err != nil {
		t.Fatal(err)
	}

	response, err := env.client.Get(env.server.URL + "/repos/" + repo.ID + "/download")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("GET download = %d, want 403", response.StatusCode)
	}
	if env.archive.count() != 0 {
		t.Fatal("archive was called for a mismatched path")
	}
}

func TestRepoFragmentRequiresAuth(t *testing.T) {
	env := newTestEnv(t)
	response, err := env.client.Get(env.server.URL + "/api/repos")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/repos = %d, want 401", response.StatusCode)
	}
}

func TestRepoFragmentAPI(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos", url.Values{
		"url":      {"https://github.com/owner/repo"},
		"root":     {env.cfg.Roots[0].Path},
		"category": {"Tools"},
		"csrf":     {csrf},
	})

	response, err := env.client.Get(env.server.URL + "/api/repos")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/repos = %d, want 200", response.StatusCode)
	}

	var payload struct {
		Count int    `json:"count"`
		HTML  string `json:"html"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Count != 1 {
		t.Fatalf("count = %d, want 1", payload.Count)
	}
	if !strings.Contains(payload.HTML, "owner/repo") {
		t.Fatalf("fragment does not contain the repository:\n%s", payload.HTML)
	}
	if !strings.Contains(payload.HTML, "repo-category") {
		t.Fatalf("fragment does not contain the category badge:\n%s", payload.HTML)
	}
}

func TestSecurityHeaders(t *testing.T) {
	env := newTestEnv(t)
	response, err := env.client.Get(env.server.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	if response.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("Content-Security-Policy header is missing")
	}
	if response.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatal("X-Frame-Options is missing")
	}
	if response.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("X-Content-Type-Options is missing")
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("Cache-Control: no-store is missing")
	}
	if !strings.Contains(response.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatal("CSP does not allow the local refresh script")
	}
}
