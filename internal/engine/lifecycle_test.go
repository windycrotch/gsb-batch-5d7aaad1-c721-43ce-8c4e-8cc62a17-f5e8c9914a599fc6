package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newLifecycleRunDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func saveLifecycleMeta(t *testing.T, dir string, s *State) {
	t.Helper()
	if err := s.Save(dir); err != nil {
		t.Fatalf("save meta: %v", err)
	}
}

func writeLifecycleFile(t *testing.T, runDir, rel, body string) {
	t.Helper()
	p := filepath.Join(runDir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func lifecycleFileExists(runDir, rel string) bool {
	_, err := os.Stat(filepath.Join(runDir, rel))
	return err == nil
}

func loadLifecycleMeta(t *testing.T, dir string) *State {
	t.Helper()
	s, err := LoadState(dir)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	return s
}

// fakePhaseWork writes one phase-prefixed JSON record through the staged writer,
// mirroring how a real phase emits products.
func fakeWriteWork(rel, body string) PhaseWork {
	return func(_ context.Context, env *PhaseEnv) error {
		return env.Writer().Write(rel, map[string]any{"path": rel, "body": body})
	}
}

func TestRunPhaseHappyPathWatermarkMatchesDirectories(t *testing.T) {
	dir := newLifecycleRunDir(t)
	saveLifecycleMeta(t, dir, &State{RunID: "r", Phases: []PhaseRecord{}})

	rec, err := RunPhase(context.Background(), dir, PhaseCollect, PhaseOptions{Script: "collect"},
		fakeWriteWork(filepath.Join(DirCollect, "org", "acme.json"), "{}"))
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if rec.Failed || rec.Num != PhaseCollect.Num {
		t.Fatalf("collect rec = %+v, want success num %d", rec, PhaseCollect.Num)
	}
	meta := loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseCollect.Num {
		t.Errorf("after collect LastPhase = %d, want %d", meta.LastPhase, PhaseCollect.Num)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirCollect, "org", "acme.json")) {
		t.Error("collect product not committed to the phase directory")
	}

	if _, err := RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirNormalize, "jobs", "a.json"), "{}")); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	meta = loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseCollect.Num {
		t.Errorf("unnumbered normalize moved LastPhase to %d", meta.LastPhase)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "a.json")) {
		t.Error("normalize product not committed")
	}

	scanWork := func(_ context.Context, env *PhaseEnv) error {
		if err := env.Writer().Write(filepath.Join(DirScan, "findings", "rule__subj.json"),
			map[string]any{"fingerprint": "fp1"}); err != nil {
			return err
		}
		return env.Writer().Write(ScanSummary(), scanSummaryStub())
	}
	if _, err := RunPhase(context.Background(), dir, PhaseScan, PhaseOptions{}, scanWork); err != nil {
		t.Fatalf("scan: %v", err)
	}
	meta = loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseScan.Num {
		t.Errorf("after scan LastPhase = %d, want %d", meta.LastPhase, PhaseScan.Num)
	}
	for _, rel := range []string{
		filepath.Join(DirCollect, "org", "acme.json"),
		filepath.Join(DirNormalize, "jobs", "a.json"),
		filepath.Join(DirScan, "findings", "rule__subj.json"),
		ScanSummary(),
	} {
		if !lifecycleFileExists(dir, rel) {
			t.Errorf("expected committed %s", rel)
		}
	}

	findings, seen, err := LoadFindings(context.Background(), &Config{Concurrency: 2}, dir,
		func(error) {})
	if err != nil {
		t.Fatalf("LoadFindings: %v", err)
	}
	if seen != 1 || len(findings) != 1 {
		t.Errorf("LoadFindings seen=%d len=%d, want 1/1 (summary must be skipped)", seen, len(findings))
	}

	if entries, err := os.ReadDir(filepath.Join(dir, txDirName)); err == nil && len(entries) != 0 {
		t.Errorf("transaction staging left behind: %v", entries)
	}
	if len(meta.Phases) != 3 {
		t.Errorf("Phases history len = %d, want 3", len(meta.Phases))
	}
}

func scanSummaryStub() map[string]any {
	return map[string]any{"rules_loaded": 1, "rules_total": 1, "total_findings": 1, "rule_fires": map[string]int{}}
}

func TestRunPhaseCancelLeavesLastGoodAndResumeCompletes(t *testing.T) {
	dir := newLifecycleRunDir(t)
	writeLifecycleFile(t, dir, filepath.Join(DirCollect, "org", "acme.json"), `{"data":{}}`)
	writeLifecycleFile(t, dir, filepath.Join(DirNormalize, "jobs", "old.json"), `{"id":"old-job"}`)
	saveLifecycleMeta(t, dir, &State{
		RunID: "r", Org: "acme", LastPhase: PhaseCollect.Num,
		Phases: []PhaseRecord{{Phase: DirNormalize, Num: PhaseUnnumbered, Failed: false}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var runErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		work := func(c context.Context, env *PhaseEnv) error {
			if err := env.Writer().Write(filepath.Join(DirNormalize, "jobs", "partial.json"),
				map[string]any{"id": "partial"}); err != nil {
				return err
			}
			close(started)
			<-c.Done()
			return c.Err()
		}
		_, runErr = RunPhase(ctx, dir, PhaseNormalize, PhaseOptions{}, work)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled phase never started writing")
	}
	cancel()
	wg.Wait()

	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("interrupted RunPhase err = %v, want context.Canceled", runErr)
	}

	meta := loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseCollect.Num {
		t.Errorf("watermark after cancel = %d, want %d (last complete numbered phase)", meta.LastPhase, PhaseCollect.Num)
	}
	var lastRec PhaseRecord
	for _, rec := range meta.Phases {
		if rec.Phase == DirNormalize {
			lastRec = rec
		}
	}
	if !lastRec.Failed {
		t.Error("cancelled normalize must be recorded as failed")
	}

	if got := readLifecycleFile(t, dir, filepath.Join(DirNormalize, "jobs", "old.json")); !strings.Contains(got, "old-job") {
		t.Errorf("last-good normalize product was damaged: %q", got)
	}
	if lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "partial.json")) {
		t.Error("partial product from the cancelled run became visible in the phase directory")
	}
	if !lifecycleFileExists(dir, filepath.Join(DirCollect, "org", "acme.json")) {
		t.Error("upstream collect product was removed by a cancelled normalize")
	}
	if _, err := os.Stat(filepath.Join(dir, txDirName)); !os.IsNotExist(err) {
		t.Errorf("staging tree not cleaned up after cancel: %v", err)
	}

	// Resume the same phase against the intact upstream products.
	resumeWork := func(_ context.Context, env *PhaseEnv) error {
		return env.Writer().Write(filepath.Join(DirNormalize, "jobs", "new.json"),
			map[string]any{"id": "new-job"})
	}
	if _, err := RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{}, resumeWork); err != nil {
		t.Fatalf("resume normalize: %v", err)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "new.json")) {
		t.Error("resumed normalize did not commit its products")
	}
	if lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "partial.json")) {
		t.Error("cancelled partial resurfaced after resume")
	}
	if !lifecycleFileExists(dir, filepath.Join(DirCollect, "org", "acme.json")) {
		t.Error("resume consumed/destroyed the collect upstream")
	}

	// The resumed run can drive the downstream scan without re-collecting.
	if _, err := RunPhase(context.Background(), dir, PhaseScan, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirScan, "findings", "f.json"), "{}")); err != nil {
		t.Fatalf("scan after resume: %v", err)
	}
	if meta := loadLifecycleMeta(t, dir); meta.LastPhase != PhaseScan.Num {
		t.Errorf("watermark after resumed scan = %d, want %d", meta.LastPhase, PhaseScan.Num)
	}
}

func readLifecycleFile(t *testing.T, runDir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(runDir, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func TestRunPhaseFailedNumberedPhaseRollsBackAndKeepsProducts(t *testing.T) {
	dir := newLifecycleRunDir(t)
	writeLifecycleFile(t, dir, filepath.Join(DirScan, "findings", "prior.json"), `{}`)
	writeLifecycleFile(t, dir, filepath.Join(DirGraph, "nodes.json"), `[]`)
	saveLifecycleMeta(t, dir, &State{RunID: "r", LastPhase: PhaseScan.Num, Phases: []PhaseRecord{}})

	boom := errors.New("rule corpus exploded")
	_, err := RunPhase(context.Background(), dir, PhaseScan, PhaseOptions{},
		func(_ context.Context, env *PhaseEnv) error {
			if werr := env.Writer().Write(filepath.Join(DirScan, "findings", "half.json"), map[string]any{}); werr != nil {
				return werr
			}
			return boom
		})
	if !errors.Is(err, boom) {
		t.Fatalf("RunPhase err = %v, want %v", err, boom)
	}

	meta := loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseScan.Num-1 {
		t.Errorf("failed scan watermark = %d, want %d", meta.LastPhase, PhaseScan.Num-1)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirScan, "findings", "prior.json")) {
		t.Error("failed scan destroyed the previous committed scan output")
	}
	if lifecycleFileExists(dir, filepath.Join(DirScan, "findings", "half.json")) {
		t.Error("half-written scan file leaked into the committed directory")
	}
	if !lifecycleFileExists(dir, filepath.Join(DirGraph, "nodes.json")) {
		t.Error("failed scan invalidated the last-good graph before its own commit")
	}
}

func TestRunPhaseRerunCollectInvalidatesAllDownstream(t *testing.T) {
	dir := newLifecycleRunDir(t)
	for _, rel := range []string{
		filepath.Join(DirCollect, "repos", "old.json"),
		filepath.Join(DirNormalize, "jobs", "old.json"),
		filepath.Join(DirScan, "findings", "old.json"),
		filepath.Join(DirGraph, "nodes.json"),
		filepath.Join(DirAttack, "p1", "findings", "f.json"),
	} {
		writeLifecycleFile(t, dir, rel, `{}`)
	}
	saveLifecycleMeta(t, dir, &State{RunID: "r", LastPhase: PhaseGraph.Num, Phases: []PhaseRecord{}})

	_, err := RunPhase(context.Background(), dir, PhaseCollect, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirCollect, "repos", "new.json"), "{}"))
	if err != nil {
		t.Fatalf("rerun collect: %v", err)
	}

	if !lifecycleFileExists(dir, filepath.Join(DirCollect, "repos", "new.json")) {
		t.Error("new collect product missing")
	}
	if lifecycleFileExists(dir, filepath.Join(DirCollect, "repos", "old.json")) {
		t.Error("old collect epoch was not replaced by the commit")
	}
	for _, rel := range []string{
		DirNormalize, DirScan, DirGraph,
		filepath.Join(DirAttack, "p1", "findings"),
	} {
		if lifecycleFileExists(dir, rel) {
			t.Errorf("downstream stale path still exists after collect rerun: %s", rel)
		}
	}
	if meta := loadLifecycleMeta(t, dir); meta.LastPhase != PhaseCollect.Num {
		t.Errorf("watermark after collect rerun = %d, want %d", meta.LastPhase, PhaseCollect.Num)
	}

	// Downstream phases can be regenerated from the new collect without mixing.
	if _, err := RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirNormalize, "jobs", "new.json"), "{}")); err != nil {
		t.Fatalf("normalize after collect rerun: %v", err)
	}
	if _, err := RunPhase(context.Background(), dir, PhaseScan, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirScan, "findings", "new.json"), "{}")); err != nil {
		t.Fatalf("scan after collect rerun: %v", err)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "new.json")) ||
		!lifecycleFileExists(dir, filepath.Join(DirScan, "findings", "new.json")) {
		t.Error("downstream regeneration did not land")
	}
}

func TestRunPhaseRerunNormalizeInvalidatesScanAndGraph(t *testing.T) {
	dir := newLifecycleRunDir(t)
	writeLifecycleFile(t, dir, filepath.Join(DirNormalize, "jobs", "old.json"), `{}`)
	writeLifecycleFile(t, dir, filepath.Join(DirScan, "findings", "old.json"), `{}`)
	writeLifecycleFile(t, dir, filepath.Join(DirGraph, "edges.json"), `[]`)
	saveLifecycleMeta(t, dir, &State{RunID: "r", LastPhase: PhaseCollect.Num, Phases: []PhaseRecord{}})

	_, err := RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirNormalize, "jobs", "new.json"), "{}"))
	if err != nil {
		t.Fatalf("rerun normalize: %v", err)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "new.json")) {
		t.Error("new normalize product missing")
	}
	if lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "old.json")) {
		t.Error("old normalize record survived the directory swap")
	}
	if lifecycleFileExists(dir, DirScan) || lifecycleFileExists(dir, DirGraph) {
		t.Error("scan/graph stale directories survived a normalize rerun")
	}
}

func TestRunPhaseRejectsFormatMismatchBeforeWork(t *testing.T) {
	dir := newLifecycleRunDir(t)
	writeLifecycleFile(t, dir, "_meta.json", `{"format": 999, "run_id": "old", "last_phase": 2}`)

	called := false
	_, err := RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{},
		func(context.Context, *PhaseEnv) error { called = true; return nil })
	if !errors.Is(err, ErrRunFormat) {
		t.Fatalf("RunPhase err = %v, want ErrRunFormat", err)
	}
	if !strings.Contains(err.Error(), "re-collect") {
		t.Errorf("format error should tell the operator to re-collect, got: %v", err)
	}
	if called {
		t.Error("phase work ran against a format-mismatched run directory")
	}
}

func TestRunLockTryAndRelease(t *testing.T) {
	dir := t.TempDir()

	lk, err := TryAcquireRunLock(dir)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := TryAcquireRunLock(dir); !errors.Is(err, ErrRunBusy) {
		t.Fatalf("second acquire = %v, want ErrRunBusy", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AcquireRunLock(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled blocking acquire = %v, want context.Canceled", err)
	}

	if err := lk.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	lk2, err := TryAcquireRunLock(dir)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := lk2.Release(); err != nil {
		t.Fatalf("second release: %v", err)
	}
}

func TestRunLockContentionAcrossGoroutines(t *testing.T) {
	dir := t.TempDir()
	holder, err := TryAcquireRunLock(dir)
	if err != nil {
		t.Fatal(err)
	}

	gotBusy := make(chan error, 1)
	go func() {
		_, err := TryAcquireRunLock(dir)
		gotBusy <- err
	}()
	select {
	case err := <-gotBusy:
		if !errors.Is(err, ErrRunBusy) {
			t.Fatalf("concurrent try = %v, want ErrRunBusy", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent lock attempt did not return")
	}

	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan error, 1)
	go func() {
		lk, err := TryAcquireRunLock(dir)
		if err == nil {
			err = lk.Release()
		}
		acquired <- err
	}()
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("acquire after release from goroutine: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("post-release acquire timed out")
	}
}

func TestRunPhaseConcurrentSameDirIsDeterministic(t *testing.T) {
	dir := newLifecycleRunDir(t)
	saveLifecycleMeta(t, dir, &State{RunID: "r", LastPhase: PhaseCollect.Num, Phases: []PhaseRecord{}})

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			work := func(_ context.Context, env *PhaseEnv) error {
				time.Sleep(time.Duration(i%3) * time.Millisecond)
				return env.Writer().Write(filepath.Join(DirNormalize, "jobs", fmt.Sprintf("w-%d.json", i)),
					map[string]any{"winner": i})
			}
			_, errs[i] = RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{}, work)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent run %d failed: %v", i, err)
		}
	}

	meta := loadLifecycleMeta(t, dir)
	if meta.LastPhase != PhaseCollect.Num {
		t.Errorf("watermark changed under concurrent normalize: %d", meta.LastPhase)
	}
	if len(meta.Phases) != n {
		t.Errorf("phase records = %d, want exactly %d serialized attempts", len(meta.Phases), n)
	}

	jobsDir := filepath.Join(dir, DirNormalize, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatalf("read committed normalize jobs: %v", err)
	}
	var markers []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "w-") {
			markers = append(markers, e.Name())
		}
	}
	if len(markers) != 1 {
		t.Fatalf("concurrent commits mixed %d epoch markers %v; exactly one winner set allowed", len(markers), markers)
	}

	if _, err := os.Stat(filepath.Join(dir, txDirName)); !os.IsNotExist(err) {
		t.Errorf("concurrent runs left tx directory: %v", err)
	}
}

func TestRecoverTxRestoresBackupAndDropsStaging(t *testing.T) {
	dir := newLifecycleRunDir(t)

	// Crash window 1: previous dir moved aside, new staged tree not yet swapped.
	crash1 := filepath.Join(dir, txDirName, "normalize-dead-1")
	if err := os.MkdirAll(filepath.Join(crash1, DirNormalize+".old", "jobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crash1, DirNormalize+".old", "jobs", "old.json"), []byte(`{"v":"old"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(crash1, DirNormalize, "jobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crash1, DirNormalize, "jobs", "new.json"), []byte(`{"v":"new-staged"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := recoverTx(dir); err != nil {
		t.Fatalf("recoverTx: %v", err)
	}
	if got := readLifecycleFile(t, dir, filepath.Join(DirNormalize, "jobs", "old.json")); !strings.Contains(got, "old") {
		t.Errorf("backup was not restored: %q", got)
	}
	if lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "new.json")) {
		t.Error("uncommitted staged tree survived recovery")
	}
	if _, err := os.Stat(filepath.Join(dir, txDirName)); !os.IsNotExist(err) {
		t.Error("tx directory not removed after recovery")
	}

	// Crash window 2: the staged tree was renamed into the final directory but
	// the rename-aside backup cleanup did not run.
	writeLifecycleFile(t, dir, filepath.Join(DirScan, "committed.json"), `{"v":"committed"}`)
	crash2 := filepath.Join(dir, txDirName, "scan-dead-2")
	if err := os.MkdirAll(filepath.Join(crash2, DirScan+".old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crash2, DirScan+".old", "prior.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recoverTx(dir); err != nil {
		t.Fatalf("recoverTx second window: %v", err)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirScan, "committed.json")) {
		t.Error("committed phase tree was disturbed by recovery")
	}
	if lifecycleFileExists(dir, filepath.Join(DirScan, "prior.json")) {
		t.Error("rename-aside backup should have been discarded when final existed")
	}
	if lifecycleFileExists(dir, filepath.Join(txDirName, "scan-dead-2")) {
		t.Error("stale tx attempt directory not removed")
	}
}

func TestWriteJSONAtomicLeavesNoTempAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "_meta.json")
	want := &State{Format: RunFormat, RunID: "atomic"}
	if err := WriteJSONAtomic(p, want); err != nil {
		t.Fatalf("WriteJSONAtomic: %v", err)
	}
	var got State
	if err := ReadJSON(p, &got); err != nil {
		t.Fatalf("ReadJSON: %v", err)
	}
	if got.RunID != "atomic" || got.Format != RunFormat {
		t.Errorf("round trip = %+v", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// TestRunLockCrossProcess exercises the OS advisory lock between two real
// processes: the re-executed test binary holds the lock, and the parent must
// see ErrRunBusy; once the child exits the kernel releases the lock and the
// parent can acquire it.
func TestRunLockCrossProcess(t *testing.T) {
	if os.Getenv("TRAJAN_LOCK_CHILD") == "1" {
		dir := os.Getenv("TRAJAN_LOCK_DIR")
		lk, err := TryAcquireRunLock(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "child acquire:", err)
			os.Exit(2)
		}
		if err := os.WriteFile(filepath.Join(dir, "child-ready"), []byte("1"), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "ready file:", err)
			os.Exit(3)
		}
		time.Sleep(2 * time.Second)
		_ = lk.Release()
		return
	}

	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRunLockCrossProcess$", "-test.v")
	cmd.Env = append(os.Environ(),
		"TRAJAN_LOCK_CHILD=1",
		"TRAJAN_LOCK_DIR="+dir,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock child: %v", err)
	}

	ready := filepath.Join(dir, "child-ready")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("lock child never signalled readiness")
	}

	if _, err := TryAcquireRunLock(dir); !errors.Is(err, ErrRunBusy) {
		t.Fatalf("parent acquire while child holds lock = %v, want ErrRunBusy", err)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("lock child exited: %v", err)
	}
	lk, err := TryAcquireRunLock(dir)
	if err != nil {
		t.Fatalf("acquire after child exit: %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestRunPhaseChecksOrderingBeforeWork(t *testing.T) {
	dir := newLifecycleRunDir(t)
	saveLifecycleMeta(t, dir, &State{RunID: "r", LastPhase: PhaseCollect.Num, Phases: []PhaseRecord{}})

	called := false
	// Graph is numbered 3; from watermark 1 that is a two-step skip.
	_, err := RunPhase(context.Background(), dir, PhaseGraph, PhaseOptions{},
		func(context.Context, *PhaseEnv) error { called = true; return nil })
	if !errors.Is(err, ErrPhaseBackStep) {
		t.Fatalf("graph at LastPhase=1 err = %v, want ErrPhaseBackStep", err)
	}
	if called {
		t.Error("work ran despite ordering violation")
	}

	// Normalize declares Needs=1 and runs at the collect watermark.
	called = false
	_, err = RunPhase(context.Background(), dir, PhaseNormalize, PhaseOptions{},
		fakeWriteWork(filepath.Join(DirNormalize, "jobs", "a.json"), "{}"))
	if err != nil {
		t.Fatalf("normalize at LastPhase=1: %v", err)
	}
	if !lifecycleFileExists(dir, filepath.Join(DirNormalize, "jobs", "a.json")) {
		t.Error("normalize product missing after gated run")
	}
}
