package services

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/emoss08/gtc/internal/core/domain"
)

// newDrainService builds a CDC service with two sinks and a shutdown drain
// window, without the DLQ layer (an unavailable sink is never parked, so it
// is irrelevant to drain behavior).
func newDrainService(t *testing.T, drain time.Duration) (*cdcService, *outageSink, *outageSink) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	down := newOutageSink("meilisearch")
	up := newOutageSink("redis-json")
	svc := NewCDCService(CDCServiceParams{
		WALReader: fakeWALReader{},
		Registry:  NewSinkRegistryWithSinks(RegistryParams{Sinks: []domain.Sink{down, up}}),
		Logger:    logger,
		Config: CDCServiceConfig{
			ParallelSinks:        true,
			StallBackoffInitial:  time.Millisecond,
			StallBackoffMax:      5 * time.Millisecond,
			ShutdownDrainTimeout: drain,
		},
	}).(*cdcService)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Stop(ctx)
	})
	return svc, down, up
}

func stopAsync(svc *cdcService) chan error {
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopped <- svc.Stop(ctx)
	}()
	return stopped
}

// A shutdown signal must not abandon a batch held for an unavailable sink:
// the drain window lets it finish when the sink recovers in time.
func TestDrainWindowLetsHeldBatchFinish(t *testing.T) {
	svc, down, up := newDrainService(t, 500*time.Millisecond)
	down.setDown(true)

	result := make(chan error, 1)
	go func() { result <- svc.handleBatch(context.Background(), batch("0/500")) }()
	eventually(t, "the stall", func() bool { return len(svc.Stalls()) == 1 })

	stopped := stopAsync(svc)

	// The drain window keeps the batch alive: without it the hold would
	// return as soon as Stop closed the shutdown channel.
	select {
	case err := <-result:
		t.Fatalf("the held batch must not be abandoned at shutdown, returned %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if stalls := svc.Stalls(); len(stalls) != 1 || stalls[0].Sink != "meilisearch" {
		t.Fatalf("the draining sink must still be reported while it drains, got %+v", stalls)
	}

	// The sink recovers inside the window: the batch completes.
	down.setDown(false)
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("the held batch must be delivered once the sink recovers: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held batch was not delivered after the sink came back")
	}
	if err := <-stopped; err != nil {
		t.Fatalf("stop failed: %v", err)
	}

	want := []string{"0/500"}
	if got := down.appliedIDs(); !slices.Equal(got, want) {
		t.Errorf("recovered sink applied %v, want %v", got, want)
	}
	if got := up.appliedIDs(); !slices.Equal(got, want) {
		t.Errorf("healthy sink applied %v, want %v exactly once", got, want)
	}
	if stalls := svc.Stalls(); len(stalls) != 0 {
		t.Errorf("no stall may remain after the drain, got %+v", stalls)
	}
}

// When the drain window ends and the sink is still down, the batch must fail
// so its position is never confirmed, and no stall record may be left behind.
func TestDrainExpiryFailsBatchAndClearsStall(t *testing.T) {
	svc, down, up := newDrainService(t, 100*time.Millisecond)
	down.setDown(true)

	result := make(chan error, 1)
	go func() { result <- svc.handleBatch(context.Background(), batch("0/600")) }()
	eventually(t, "the stall", func() bool { return len(svc.Stalls()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Stop(ctx); err != nil {
		t.Fatalf("stop failed: %v", err)
	}

	select {
	case err := <-result:
		if err == nil || !errors.Is(err, domain.ErrSinkProcessFailed) {
			t.Fatalf("the batch must fail when the drain window ends so its LSN is not confirmed, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held batch was not failed after the drain window ended")
	}

	if stalls := svc.Stalls(); len(stalls) != 0 {
		t.Errorf("no stall may remain once the drain window ends, got %+v", stalls)
	}
	if got := up.appliedIDs(); !slices.Equal(got, []string{"0/600"}) {
		t.Errorf("the healthy sink took the batch once and is not re-sent it, got %v", got)
	}
	if got := down.appliedIDs(); len(got) != 0 {
		t.Errorf("the down sink applied %v, want nothing", got)
	}
}

// With no drain window configured, shutdown fails a held batch immediately —
// the pre-drain behavior — and still leaves no stall behind.
func TestZeroDrainWindowFailsHeldBatchImmediately(t *testing.T) {
	svc, down, _ := newDrainService(t, 0)
	down.setDown(true)

	result := make(chan error, 1)
	go func() { result <- svc.handleBatch(context.Background(), batch("0/700")) }()
	eventually(t, "the stall", func() bool { return len(svc.Stalls()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Stop(ctx); err != nil {
		t.Fatalf("stop failed: %v", err)
	}

	select {
	case err := <-result:
		if err == nil || !errors.Is(err, domain.ErrSinkProcessFailed) {
			t.Fatalf("the batch must fail at once without a drain window, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held batch was not failed")
	}
	if stalls := svc.Stalls(); len(stalls) != 0 {
		t.Errorf("no stall may remain after shutdown, got %+v", stalls)
	}
}
