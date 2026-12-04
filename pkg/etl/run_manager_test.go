package etl

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// waitTerminal polls until the run converges to a terminal state or the
// deadline passes — every test here asserts on the terminal state, which is
// exactly the guarantee the RunManager exists to provide.
func waitTerminal(t *testing.T, m *RunManager, id string) *Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run := m.Get(id)
		if run != nil && run.Status.Terminal() {
			return run
		}
		time.Sleep(5 * time.Millisecond)
	}
	run := m.Get(id)
	t.Fatalf("run %v did not converge to a terminal state within 5s (last: %+v)", id, run)
	return nil
}

func TestTriggerRunsToSuccess(t *testing.T) {
	var calls atomic.Int32
	m := NewRunManager(func() error {
		calls.Add(1)
		return nil
	})

	accepted, err := m.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("Trigger returned error: %v", err)
	}
	if accepted.Status != RunStatusQueued {
		t.Fatalf("freshly accepted run should be queued, got %q", accepted.Status)
	}
	if accepted.Trigger != TriggerManual {
		t.Fatalf("expected trigger %q, got %q", TriggerManual, accepted.Trigger)
	}

	run := waitTerminal(t, m, accepted.ID)
	if run.Status != RunStatusSuccess {
		t.Fatalf("expected success, got %q (error: %q)", run.Status, run.Error)
	}
	if run.StartedAt == nil {
		t.Error("StartedAt must be set once the run executes")
	}
	if run.FinishedAt == nil {
		t.Error("FinishedAt must be set on a terminal run")
	}
	if run.Error != "" {
		t.Errorf("successful run must not carry an error, got %q", run.Error)
	}
	if calls.Load() != 1 {
		t.Errorf("run function should have executed exactly once, got %d", calls.Load())
	}
	if m.Current() != nil {
		t.Error("no run may remain active after it finishes")
	}
}

func TestDuplicateTriggerIsRefusedNotDuplicated(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	m := NewRunManager(func() error {
		calls.Add(1)
		<-release
		return nil
	})

	first, err := m.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("first trigger failed: %v", err)
	}

	// Simulate the operator mashing "check now" plus a cron tick landing
	// mid-run: every extra trigger must be refused, none may start work.
	for _, trigger := range []string{TriggerManual, TriggerCron, TriggerManual} {
		if _, err := m.Trigger(trigger); !errors.Is(err, ErrRunInProgress) {
			t.Fatalf("trigger %q while running: expected ErrRunInProgress, got %v", trigger, err)
		}
	}

	current := m.Current()
	if current == nil || current.ID != first.ID {
		t.Fatalf("Current() should report the original run %s, got %+v", first.ID, current)
	}

	close(release)
	waitTerminal(t, m, first.ID)

	if calls.Load() != 1 {
		t.Fatalf("run function executed %d times; duplicate triggers must not duplicate work", calls.Load())
	}

	// After the run converges, a new trigger is accepted again.
	second, err := m.Trigger(TriggerCron)
	if err != nil {
		t.Fatalf("trigger after previous run finished should be accepted, got %v", err)
	}
	waitTerminal(t, m, second.ID)
	if calls.Load() != 2 {
		t.Fatalf("expected 2 total executions, got %d", calls.Load())
	}
}

func TestFailedRunKeepsError(t *testing.T) {
	m := NewRunManager(func() error {
		return errors.New("falha simulada no download")
	})

	accepted, err := m.Trigger(TriggerCron)
	if err != nil {
		t.Fatalf("Trigger returned error: %v", err)
	}

	run := waitTerminal(t, m, accepted.ID)
	if run.Status != RunStatusFailed {
		t.Fatalf("expected failed, got %q", run.Status)
	}
	if run.Error != "falha simulada no download" {
		t.Errorf("error message not preserved, got %q", run.Error)
	}
	if run.FinishedAt == nil {
		t.Error("failed run must still record its end time")
	}
}

func TestPanickingRunConvergesToFailed(t *testing.T) {
	m := NewRunManager(func() error {
		panic("boom")
	})

	accepted, err := m.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("Trigger returned error: %v", err)
	}

	run := waitTerminal(t, m, accepted.ID)
	if run.Status != RunStatusFailed {
		t.Fatalf("a panic must converge to failed, got %q", run.Status)
	}
	if run.Error == "" {
		t.Error("panic must be captured as the run's error")
	}
	if run.FinishedAt == nil {
		t.Error("FinishedAt must be set even when the run panics")
	}
}

func TestShutdownRefusesNewTriggersAndDrains(t *testing.T) {
	release := make(chan struct{})
	m := NewRunManager(func() error {
		<-release
		return nil
	})

	first, err := m.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}

	m.BeginShutdown()

	if _, err := m.Trigger(TriggerManual); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("trigger during shutdown: expected ErrShuttingDown, got %v", err)
	}
	if _, err := m.Trigger(TriggerCron); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("cron trigger during shutdown: expected ErrShuttingDown, got %v", err)
	}

	// The in-flight run is not interrupted by the shutdown request: Wait
	// blocks until it finishes on its own.
	drained := make(chan bool, 1)
	go func() { drained <- m.Wait(5 * time.Second) }()

	select {
	case d := <-drained:
		t.Fatalf("Wait returned %v before the active run finished", d)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if d := <-drained; !d {
		t.Fatal("Wait should report drained once the active run finishes")
	}

	run := waitTerminal(t, m, first.ID)
	if run.Status != RunStatusSuccess {
		t.Fatalf("in-flight run should complete successfully during drain, got %q", run.Status)
	}
}

func TestWaitTimesOutWhenRunOutlivesDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	m := NewRunManager(func() error {
		<-release
		return nil
	})

	if _, err := m.Trigger(TriggerBoot); err != nil {
		t.Fatalf("trigger failed: %v", err)
	}

	start := time.Now()
	if m.Wait(50 * time.Millisecond) {
		t.Fatal("Wait must report not-drained when the run outlives the timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Wait should return shortly after the timeout, took %v", elapsed)
	}
}

func TestRestartLeavesNoStaleRunningRun(t *testing.T) {
	// Run state is in-memory by design: a "restart" (a fresh manager, as
	// happens when the process is relaunched) must not report the previous
	// process's unfinished run as still active.
	release := make(chan struct{})
	defer close(release)
	first := NewRunManager(func() error {
		<-release
		return nil
	})
	if _, err := first.Trigger(TriggerBoot); err != nil {
		t.Fatalf("trigger failed: %v", err)
	}

	restarted := NewRunManager(first.runFn)
	if got := restarted.Current(); got != nil {
		t.Fatalf("fresh manager must not report an active run, got %+v", got)
	}
	if got := restarted.List(); len(got) != 0 {
		t.Fatalf("fresh manager must have empty history, got %d runs", len(got))
	}
}

func TestListReturnsNewestFirst(t *testing.T) {
	m := NewRunManager(func() error { return nil })

	first, err := m.Trigger(TriggerBoot)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	waitTerminal(t, m, first.ID)

	second, err := m.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	waitTerminal(t, m, second.ID)

	runs := m.List()
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs in history, got %d", len(runs))
	}
	if runs[0].ID != second.ID || runs[1].ID != first.ID {
		t.Fatalf("expected newest first [%s %s], got [%s %s]", second.ID, first.ID, runs[0].ID, runs[1].ID)
	}
	for _, r := range runs {
		if !r.Status.Terminal() {
			t.Errorf("run %s stuck in non-terminal state %q", r.ID, r.Status)
		}
	}
}
