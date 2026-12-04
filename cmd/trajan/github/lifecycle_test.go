package github

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/praetorian-inc/trajan/internal/engine"
)

// A minimal but real collect fixture: one default-branch repo with a workflow
// containing a job. Every normalize/scan step runs against local files only;
// no token or network is involved.
func seedCommandRunDir(t *testing.T, format int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.MkdirAll(filepath.Join(dir, engine.DirCollect, "workflows", "acme"), 0o755); err != nil {
		t.Fatal(err)
	}
	workflow := `name: CI
on:
  push:
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - name: Checkout
        uses: actions/checkout@v4
`
	if err := os.WriteFile(filepath.Join(dir, engine.DirCollect, "workflows", "acme", "ci.yml"),
		[]byte(workflow), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, engine.DirCollect, "org"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, engine.DirCollect, "org", "acme.json"),
		[]byte(`{"data":{"actions_workflow_permissions":{"default_workflow_permissions":"read"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	meta := &engine.State{
		Format:    format,
		RunID:     "cmd-run",
		Platform:  "gh",
		Scope:     "acme",
		Org:       "acme",
		LastPhase: engine.PhaseCollect.Num,
		Phases:    []engine.PhaseRecord{},
	}
	if err := meta.Save(dir); err != nil {
		t.Fatalf("seed meta: %v", err)
	}
	return dir
}

func executeGitHubCommand(t *testing.T, ctx context.Context, args ...string) error {
	t.Helper()
	cmd := newGitHubCmd()
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetContext(ctx)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestGitHubCommandCancelThenResumeAndScan(t *testing.T) {
	dir := seedCommandRunDir(t, engine.RunFormat)

	// A context already canceled is the deterministic equivalent of Ctrl-C
	// landing while normalize is entering its repo loop.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err := executeGitHubCommand(t, canceled, "normalize", "--path", dir)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled normalize command err = %v, want context.Canceled", err)
	}

	meta, err := engine.LoadState(dir)
	if err != nil {
		t.Fatalf("LoadState after cancel: %v", err)
	}
	if meta.LastPhase != engine.PhaseCollect.Num {
		t.Errorf("watermark after cancelled command = %d, want %d", meta.LastPhase, engine.PhaseCollect.Num)
	}
	if _, err := os.Stat(filepath.Join(dir, engine.DirNormalize)); !os.IsNotExist(err) {
		t.Error("cancelled normalize left a visible phase directory with partial products")
	}
	if _, err := os.Stat(filepath.Join(dir, ".tx")); !os.IsNotExist(err) {
		t.Error("cancelled command left a .tx staging directory")
	}
	if _, err := os.Stat(filepath.Join(dir, engine.DirCollect, "workflows", "acme", "ci.yml")); err != nil {
		t.Error("the collect upstream fixture was disturbed by the cancelled normalize")
	}

	// Re-run the same staged subcommand against the intact upstream products.
	if err := executeGitHubCommand(t, context.Background(), "normalize", "--path", dir); err != nil {
		t.Fatalf("resume normalize command: %v", err)
	}
	jobRel := filepath.Join(engine.DirNormalize, "jobs", "acme__ci__build.json")
	if _, err := os.Stat(filepath.Join(dir, jobRel)); err != nil {
		t.Fatalf("resumed normalize did not commit %s: %v", jobRel, err)
	}
	meta, err = engine.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if meta.LastPhase != engine.PhaseCollect.Num {
		t.Errorf("normalize must not move the numbered watermark: %d", meta.LastPhase)
	}

	// The downstream scan command runs through the real cobra entry and the
	// shared detection engine, ending with a watermark that matches the dirs.
	if err := executeGitHubCommand(t, context.Background(), "scan", "--path", dir, "--concurrency", "1"); err != nil {
		t.Fatalf("scan command after resume: %v", err)
	}
	meta, err = engine.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if meta.LastPhase != engine.PhaseScan.Num {
		t.Errorf("watermark after scan = %d, want %d", meta.LastPhase, engine.PhaseScan.Num)
	}
	if _, err := os.Stat(filepath.Join(dir, engine.ScanSummary())); err != nil {
		t.Fatalf("scan summary missing: %v", err)
	}
	findings, seen, err := engine.LoadFindings(context.Background(), &engine.Config{Concurrency: 1}, dir,
		func(error) {})
	if err != nil {
		t.Fatalf("LoadFindings through the committed scan dir: %v", err)
	}
	if seen < 0 || len(findings) != seen {
		t.Fatalf("LoadFindings mismatch: seen=%d len=%d", seen, len(findings))
	}

	for _, rel := range []string{
		filepath.Join(engine.DirCollect, "workflows", "acme", "ci.yml"),
		jobRel,
		engine.ScanSummary(),
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Errorf("final run dir missing consistent product %s: %v", rel, err)
		}
	}
}

func TestGitHubCommandRejectsFormatMismatchedRunDir(t *testing.T) {
	dir := seedCommandRunDir(t, engine.RunFormat)
	// Bypass State.Save, which stamps the current format: a stale _meta.json
	// must reach LoadState untouched.
	if err := engine.WriteJSON(filepath.Join(dir, "_meta.json"),
		map[string]any{"format": engine.RunFormat + 100, "run_id": "old", "last_phase": 1}); err != nil {
		t.Fatal(err)
	}

	err := executeGitHubCommand(t, context.Background(), "normalize", "--path", dir)
	if !errors.Is(err, engine.ErrRunFormat) {
		t.Fatalf("normalize on stale format err = %v, want ErrRunFormat", err)
	}
	if _, err := os.Stat(filepath.Join(dir, engine.DirNormalize)); !os.IsNotExist(err) {
		t.Error("a format-mismatched run directory must not be advanced")
	}
}

func TestGitHubCommandRerunNormalizeClearsDownstream(t *testing.T) {
	dir := seedCommandRunDir(t, engine.RunFormat)
	for _, rel := range []string{
		filepath.Join(engine.DirScan, "findings", "old.json"),
		filepath.Join(engine.DirGraph, "nodes.json"),
		filepath.Join(engine.DirAttack, "plan-x", "findings", "f.json"),
	} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := executeGitHubCommand(t, context.Background(), "normalize", "--path", dir); err != nil {
		t.Fatalf("rerun normalize command: %v", err)
	}

	for _, rel := range []string{engine.DirScan, engine.DirGraph,
		filepath.Join(engine.DirAttack, "plan-x", "findings")} {
		if _, err := os.Stat(filepath.Join(dir, rel)); !os.IsNotExist(err) {
			t.Errorf("downstream path survived the normalize rerun: %s", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.Join(engine.DirNormalize, "jobs", "acme__ci__build.json"))); err != nil {
		t.Errorf("new normalize output missing: %v", err)
	}
}

func TestGitHubCommandConcurrentRunsAreSerializedByLock(t *testing.T) {
	dir := seedCommandRunDir(t, engine.RunFormat)

	// One execution holds the run lock directly; the real normalize command
	// must wait for it rather than race the directory.
	lock, err := engine.TryAcquireRunLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- executeGitHubCommand(t, context.Background(), "normalize", "--path", dir)
	}()

	select {
	case err := <-done:
		t.Fatalf("command proceeded while the lock was held: %v", err)
	case <-time.After(2 * time.Second):
	}

	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("normalize after lock release: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("blocked normalize command did not finish after lock release")
	}

	if _, err := os.Stat(filepath.Join(dir, filepath.Join(engine.DirNormalize, "jobs", "acme__ci__build.json"))); err != nil {
		t.Fatalf("normalized product missing after serialized run: %v", err)
	}
}
