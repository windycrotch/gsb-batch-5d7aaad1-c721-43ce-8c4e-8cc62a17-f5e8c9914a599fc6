package scaler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/testutil"
)

// How many more of a min the ledger could book now (rfc GHA-041).
func TestLedgerFreeSlots(t *testing.T) {
	l, _ := testLedger(16, 64<<10)
	big := Capacity{CPUs: 4, MemoryMB: 16 << 10}
	if n := l.FreeSlots("a", big, 0, 50); n != 4 {
		t.Fatalf("empty host: 16 CPUs / 4 and 64 GB / 16 = 4, got %d", n)
	}
	for i := 0; i < 3; i++ {
		if r := l.TryBook("a", fmt.Sprint("a/r", i), big, 0); r != nil {
			t.Fatal(r)
		}
	}
	if n := l.FreeSlots("a", big, 0, 50); n != 1 {
		t.Fatalf("three booked: one left, got %d", n)
	}
	// the tightest resource decides: memory here
	if n := l.FreeSlots("b", Capacity{CPUs: 1, MemoryMB: 8 << 10}, 0, 50); n != 2 {
		t.Fatalf("4 CPUs and 16 GB left, 1 CPU / 8 GB each: 2, got %d", n)
	}
	if n := l.FreeSlots("a", Capacity{}, 0, 50); n != -1 {
		t.Fatalf("no min: unlimited (-1), got %d", n)
	}
	if n := l.FreeSlots("a", big, 0, 0); n != 0 {
		t.Fatalf("capped at limit 0, got %d", n)
	}
	var nilLedger *Ledger
	if n := nilLedger.FreeSlots("a", big, 0, 50); n != -1 {
		t.Fatalf("no ledger: unlimited, got %d", n)
	}
}

// The room a waiting claim of another profile needs is not on offer; room it
// does not need is (rfc GHA-011's no-starvation rule, unchanged).
func TestLedgerFreeSlotsRespectsWaitingClaims(t *testing.T) {
	l, _ := testLedger(16, 64<<10)
	small := Capacity{CPUs: 2, MemoryMB: 4 << 10}
	big := Capacity{CPUs: 12, MemoryMB: 8 << 10}
	for i := 0; i < 4; i++ { // 8 CPUs booked before big asks
		if r := l.TryBook("small", fmt.Sprint("small/r", i), small, 0); r != nil {
			t.Fatal(r)
		}
	}
	if r := l.TryBook("big", "big/r0", big, 0); r == nil {
		t.Fatal("big must wait: 8 CPUs free, it needs 12")
	}
	// big gets its 12 once the 8 booked before it are gone, if nothing new is
	// booked: 16 - 12 = 4 CPUs are room big does not need, so 2 small fit.
	if n := l.FreeSlots("small", small, 0, 50); n != 2 {
		t.Fatalf("room big does not need: 2 small, got %d", n)
	}
	for i := 4; i < 6; i++ { // take that room
		if r := l.TryBook("small", fmt.Sprint("small/r", i), small, 0); r != nil {
			t.Fatal(r)
		}
	}
	if n := l.FreeSlots("small", small, 0, 50); n != 0 {
		t.Fatalf("4 CPUs free but every more one would delay big: 0, got %d", n)
	}
	l.Withdraw("big")
	if n := l.FreeSlots("small", small, 0, 50); n != 2 {
		t.Fatalf("claim gone: 4 CPUs / 2 = 2, got %d", n)
	}
}

// What the scale set advertises: what it holds plus what fits, within maxRunners.
func TestAdvertised(t *testing.T) {
	for _, c := range []struct {
		name                  string
		committed, fits, maxR int
		want                  int
	}{
		{"room for more", 3, 4, 20, 7},
		{"full host holds what it has", 5, 0, 20, 5},
		{"capped by maxRunners", 18, 10, 20, 20},
		{"no admission: maxRunners", 2, -1, 20, 20},
		{"holds more than max (shrunk config)", 25, 0, 20, 25},
	} {
		if got := advertised(c.committed, c.fits, c.maxR); got != c.want {
			t.Errorf("%s: advertised(%d, %d, %d) = %d, want %d", c.name, c.committed, c.fits, c.maxR, got, c.want)
		}
	}
}

func advScaler(t *testing.T, rt *testutil.Fake, profile string, maxR int, l *Ledger, need Capacity, on bool) *Scaler {
	t.Helper()
	s := New(Options{Profile: profile, ScaleSetName: "ci", MaxRunners: maxR, NamePrefix: "gha-" + profile + "-",
		MaxLifetime: time.Hour, IdleTimeout: time.Hour, Ledger: l, Need: need, Advertise: on}, &fakePool{}, rt)
	t.Cleanup(func() { s.Shutdown(context.Background(), true) })
	return s
}

// The advertised capacity follows the host: 4 slots on an empty host, 0 more
// once another profile filled it, back up when its runners are gone.
func TestScalerCapacityFollowsTheHost(t *testing.T) {
	rt := testutil.NewFake()
	l := NewLedger(Capacity{CPUs: 16, MemoryMB: 1 << 20}, nil)
	ours := advScaler(t, rt, "ours", 20, l, Capacity{CPUs: 4}, true)
	other := advScaler(t, rt, "other", 20, l, Capacity{CPUs: 4}, false)
	ctx := context.Background()
	if c := ours.Capacity(); c != 4 {
		t.Fatalf("empty 16-CPU host, 4-CPU min: 4, got %d", c)
	}
	_ = ours.HandleEvent(ctx, ev(stats(1)))
	if ours.Count() != 1 {
		t.Fatal("one job, one runner")
	}
	if c := ours.Capacity(); c != 4 {
		t.Fatalf("1 runner + 3 more fit: 4, got %d", c)
	}
	_ = other.HandleEvent(ctx, ev(stats(3)))
	if other.Count() != 3 {
		t.Fatalf("other takes the rest: 3, got %d", other.Count())
	}
	if c := ours.Capacity(); c != 1 {
		t.Fatalf("host full: we advertise only the runner we hold (1), got %d", c)
	}
	if c := other.Capacity(); c != 20 {
		t.Fatalf("advertise off: maxRunners (20), got %d", c)
	}
	// a job GitHub gave us that has no runner yet still counts as held
	_ = ours.HandleEvent(ctx, ev(stats(2)))
	if c := ours.Capacity(); c != 2 {
		t.Fatalf("2 jobs given (1 waits for room): never below what we hold, got %d", c)
	}
	cs, _ := rt.List(ctx, "other/ci")
	for _, c := range cs {
		rt.Exit(c.ID)
	}
	waitFor(t, func() bool { return other.Count() == 0 && l.Booked().CPUs <= 8 })
	if c := ours.Capacity(); c < 3 {
		t.Fatalf("room freed: more than what we hold again, got %d", c)
	}
}

// Without a min there is no admission: maxRunners, as before.
func TestScalerCapacityWithoutMin(t *testing.T) {
	rt := testutil.NewFake()
	s := advScaler(t, rt, "p", 7, NewLedger(Capacity{CPUs: 16, MemoryMB: 1 << 20}, nil), Capacity{}, true)
	if c := s.Capacity(); c != 7 {
		t.Fatalf("no min: maxRunners 7, got %d", c)
	}
}
