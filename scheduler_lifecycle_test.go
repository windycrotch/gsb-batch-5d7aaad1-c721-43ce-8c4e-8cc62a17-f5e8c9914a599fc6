package ginboot

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// The behaviour under test is the lifecycle of a long-running scheduler:
// what a start replays from the downtime before it, how overlapping triggers
// are refused, how a panicking run is recovered, and what a stop drains,
// abandons, and refuses afterwards.

// exprFiringAgo builds a daily cron expression whose most recent firing was
// the given age, so a test can place a missed firing precisely without
// waiting for one.
func exprFiringAgo(ago time.Duration) string {
	then := time.Now().UTC().Add(-ago)
	return fmt.Sprintf("%d %d * * *", then.Minute(), then.Hour())
}

// waitFor polls cond until it holds or the deadline passes, and fails the
// test if it never does.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// --- catch-up ---------------------------------------------------------------

func TestCatchUpReplaysTheMissedFiringOnStart(t *testing.T) {
	// A firing one minute ago falls inside the five-minute window; the next is
	// tomorrow. If the task runs promptly after Start, it can only be the
	// catch-up — no natural firing is due for a day.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "missed-while-down",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	waitFor(t, "the catch-up run", func() bool { return runs.Load() == 1 })

	// And it happens exactly once: the missed firing is claimed, not looped.
	time.Sleep(150 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("the missed firing ran %d times, want exactly 1", got)
	}
}

func TestCatchUpDoesNotTraceOlderMisses(t *testing.T) {
	// The boundary of the feature: a firing ten minutes old is beyond the
	// most recent window, and a process that was down for longer does not
	// spend its first minute re-running the day.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "old-miss",
		CronExpr: exprFiringAgo(10 * time.Minute),
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	time.Sleep(200 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("a firing older than one window was traced: ran %d times", got)
	}
}

func TestIntervalTasksAreNotCaughtUp(t *testing.T) {
	// An interval measures from a running process; there is no missed firing
	// to reconstruct. The ticker starts now, so nothing runs before the first
	// interval elapses.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "plain-interval",
		Interval: time.Hour,
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	time.Sleep(150 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("an interval task ran at startup without RunOnStartup: %d runs", got)
	}
}

func TestCatchUpIsNotRepeatedAcrossARestart(t *testing.T) {
	// Stop and start again inside the same window: the firing was claimed by
	// the first start's catch-up, and a scheduler that replays it again has
	// run one firing twice.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "restart-safe",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the first catch-up", func() bool { return runs.Load() == 1 })
	scheduler.Stop(time.Second)

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)
	time.Sleep(150 * time.Millisecond)

	if got := runs.Load(); got != 1 {
		t.Fatalf("the same firing ran again after a restart: %d runs, want 1", got)
	}
}

func TestRunOnStartupSubsumesTheCatchUp(t *testing.T) {
	// RunOnStartup already runs the task immediately; stacking the catch-up on
	// top would run the same missed work twice at every boot.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:         "eager",
		CronExpr:     exprFiringAgo(time.Minute),
		RunOnStartup: true,
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	waitFor(t, "the startup run", func() bool { return runs.Load() == 1 })
	time.Sleep(150 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("RunOnStartup and the catch-up both fired: %d runs, want 1", got)
	}
}

// --- overlap ----------------------------------------------------------------

func TestCatchUpAndTriggerNeverRunConcurrently(t *testing.T) {
	// The catch-up holds the task; a trigger arriving while it runs must be
	// skipped, not queued — two copies of the same job running at once is the
	// failure SkipOverlaps exists to prevent.
	scheduler := NewScheduler(nil)

	release := make(chan struct{})
	var started, concurrent, maxConcurrent atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "single-copy",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(context.Context) error {
		started.Add(1)
		cur := concurrent.Add(1)
		for {
			old := maxConcurrent.Load()
			if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
				break
			}
		}
		<-release
		concurrent.Add(-1)
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the catch-up to be running", func() bool { return started.Load() == 1 })

	// A manual trigger while the catch-up holds the task.
	if err := scheduler.ExecuteWorkerByName(context.Background(), "single-copy"); err != nil {
		t.Fatalf("a skipped overlap should report nil, not %v", err)
	}

	close(release)
	scheduler.Stop(time.Second)

	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("the task ran %d copies at once", got)
	}
	if got := started.Load(); got != 1 {
		t.Fatalf("the overlapping trigger executed instead of skipping: %d runs", got)
	}
}

// --- failure recovery -------------------------------------------------------

func TestCatchUpPanicIsRecoveredAndReleasesTheTask(t *testing.T) {
	// A panicking catch-up must be recorded as a failure and, just as much,
	// must not wedge the task: a worker stuck "running" refuses every later
	// trigger forever.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "panics-once",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(context.Context) error {
		if runs.Add(1) == 1 {
			panic("boom on catch-up")
		}
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	waitFor(t, "the panicking catch-up", func() bool { return runs.Load() == 1 })
	waitFor(t, "the task to be released", func() bool {
		return len(scheduler.RunningTasks()) == 0
	})

	// The schedule that follows is unaffected: a later trigger runs normally.
	if err := scheduler.ExecuteWorkerByName(context.Background(), "panics-once"); err != nil {
		t.Fatalf("the run after a panicked catch-up failed: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("expected the follow-up trigger to run, got %d runs", got)
	}
}

func TestCatchUpErrorDoesNotAffectLaterTriggers(t *testing.T) {
	scheduler := NewScheduler(nil)

	boom := errors.New("catch-up failed")
	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "fails-once",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(context.Context) error {
		if runs.Add(1) == 1 {
			return boom
		}
		return nil
	})

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)

	waitFor(t, "the failing catch-up", func() bool { return runs.Load() == 1 })

	if err := scheduler.ExecuteWorkerByName(context.Background(), "fails-once"); err != nil {
		t.Fatalf("a failed catch-up poisoned later triggers: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("expected the follow-up trigger to run, got %d runs", got)
	}
}

// --- shutdown ---------------------------------------------------------------

func TestStopDrainsTheRunningTask(t *testing.T) {
	// Stop waits for the in-flight run: it must not return while the task is
	// still working, and must return once it finishes.
	scheduler := NewScheduler(nil)

	release := make(chan struct{})
	var started atomic.Bool
	scheduler.RegisterTask(TaskOptions{
		Name:         "slow",
		Interval:     time.Hour,
		RunOnStartup: true,
	}, func(context.Context) error {
		started.Store(true)
		<-release
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the task to be running", started.Load)

	stopped := make(chan struct{})
	go func() {
		scheduler.Stop(2 * time.Second)
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned while a task was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the running task finished")
	}
}

func TestStopTimeoutAbandonsAndNamesTheStraggler(t *testing.T) {
	// A task that ignores the deadline cannot be killed, but it must be
	// observable: Stop returns after the timeout and RunningTasks names what
	// is still going.
	scheduler := NewScheduler(nil)

	release := make(chan struct{})
	defer close(release)
	var started atomic.Bool
	scheduler.RegisterTask(TaskOptions{
		Name:         "straggler",
		Interval:     time.Hour,
		RunOnStartup: true,
	}, func(context.Context) error {
		started.Store(true)
		<-release
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the task to be running", started.Load)

	scheduler.Stop(50 * time.Millisecond)

	running := scheduler.RunningTasks()
	if len(running) != 1 || running[0] != "straggler" {
		t.Fatalf("the abandoned task is not observable: RunningTasks() = %v", running)
	}
}

func TestNoTaskStartsAfterStop(t *testing.T) {
	// After Stop returns, nothing starts again: not the interval loop, and not
	// a manual trigger.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "ticker",
		Interval: 20 * time.Millisecond,
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the loop to run at least once", func() bool { return runs.Load() > 0 })
	scheduler.Stop(time.Second)

	frozen := runs.Load()
	time.Sleep(100 * time.Millisecond)
	if got := runs.Load(); got != frozen {
		t.Fatalf("the loop fired after Stop: %d runs, was %d", got, frozen)
	}

	if err := scheduler.ExecuteWorkerByName(context.Background(), "ticker"); !errors.Is(err, ErrSchedulerStopped) {
		t.Fatalf("a manual trigger after Stop returned %v, want ErrSchedulerStopped", err)
	}
	if got := runs.Load(); got != frozen {
		t.Fatal("the manual trigger executed after Stop")
	}
}

func TestCatchUpCompletesOrIsAbandonedBeforeStopReturns(t *testing.T) {
	// Stop landing in the middle of a catch-up: the catch-up's context is
	// cancelled, and Stop does not return while the catch-up is still on the
	// books. After Stop returns, nothing is running.
	scheduler := NewScheduler(nil)

	catchUpEntered := make(chan struct{})
	var catchUpReturned atomic.Bool
	scheduler.RegisterTask(TaskOptions{
		Name:     "caught-mid-stop",
		CronExpr: exprFiringAgo(time.Minute),
	}, func(ctx context.Context) error {
		close(catchUpEntered)
		<-ctx.Done() // abandoned by Stop
		catchUpReturned.Store(true)
		return ctx.Err()
	})

	scheduler.Start(context.Background())
	select {
	case <-catchUpEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the catch-up never started")
	}

	scheduler.Stop(2 * time.Second)

	if !catchUpReturned.Load() {
		t.Fatal("Stop returned while the catch-up was still executing")
	}
	if running := scheduler.RunningTasks(); len(running) != 0 {
		t.Fatalf("tasks still running after Stop returned: %v", running)
	}
}

func TestStartAfterStopResumesScheduling(t *testing.T) {
	// Stop is a lifecycle boundary, not the end of the process: a later Start
	// accepts triggers again.
	scheduler := NewScheduler(nil)

	var runs atomic.Int32
	scheduler.RegisterTask(TaskOptions{
		Name:     "resumable",
		Interval: 20 * time.Millisecond,
	}, func(context.Context) error {
		runs.Add(1)
		return nil
	})

	scheduler.Start(context.Background())
	waitFor(t, "the first lifecycle", func() bool { return runs.Load() > 0 })
	scheduler.Stop(time.Second)

	scheduler.Start(context.Background())
	defer scheduler.Stop(time.Second)
	before := runs.Load()
	waitFor(t, "the restarted lifecycle", func() bool { return runs.Load() > before })
}

// --- internals --------------------------------------------------------------

func TestMissedFiringIsBoundedAndClaimedOnce(t *testing.T) {
	now := time.Date(2026, 8, 23, 14, 37, 0, 0, time.UTC)

	// Fired two minutes ago: inside the window, unclaimed — due for catch-up.
	task := mustSchedule(t, "35 14 * * *")
	firing, missed := task.missedFiring(5*time.Minute, now)
	if !missed {
		t.Fatal("a firing two minutes old was not reported missed")
	}
	if want := time.Date(2026, 8, 23, 14, 35, 0, 0, time.UTC); !firing.Equal(want) {
		t.Fatalf("missed firing = %v, want %v", firing, want)
	}

	// Once claimed, the same firing is not missed again.
	task.claimFiring(firing)
	if _, missed := task.missedFiring(5*time.Minute, now); missed {
		t.Fatal("a claimed firing was reported missed again")
	}

	// Fired ten minutes ago: beyond the window, not traced.
	old := mustSchedule(t, "27 14 * * *")
	if _, missed := old.missedFiring(5*time.Minute, now); missed {
		t.Fatal("a firing older than one window was traced")
	}

	// An interval task has no firing to miss.
	interval := &ScheduledTask{options: TaskOptions{Name: "i", Interval: time.Hour}}
	if _, missed := interval.missedFiring(5*time.Minute, now); missed {
		t.Fatal("an interval task reported a missed firing")
	}
}

func TestRunningTasksIsEmptyWhenIdle(t *testing.T) {
	scheduler := NewScheduler(nil)
	scheduler.RegisterTask(TaskOptions{Name: "idle", Interval: time.Hour}, func(context.Context) error {
		return nil
	})

	if running := scheduler.RunningTasks(); len(running) != 0 {
		t.Fatalf("an idle scheduler reported running tasks: %v", running)
	}
}
