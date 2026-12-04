package scaler

import (
	"context"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// rfc GHA-029: reloaded values apply to the next decision; running runners
// keep the template they were started with.

func TestUpdateAppliesToNextDecision(t *testing.T) {
	s, rt, _, _, _ := newTest(t, 0, 2)
	ctx := context.Background()
	if err := s.HandleEvent(ctx, ev(stats(5))); err != nil || rt.Count() != 2 {
		t.Fatalf("cap 2: %d %v", rt.Count(), err)
	}
	l := *s.live()
	l.MaxRunners = 4
	l.Template.Image = "img:v2"
	s.Update(l)
	if err := s.HandleEvent(ctx, ev(stats(5))); err != nil || rt.Count() != 4 {
		t.Fatalf("raised cap 4: %d %v", rt.Count(), err)
	}
	images := map[string]int{}
	for _, sp := range rt.Started {
		images[sp.Image]++
	}
	if images["img"] != 2 || images["img:v2"] != 2 {
		t.Fatalf("old runners keep their image, new ones get the new: %v", images)
	}
	l.MinRunners = 3
	s.Update(l)
	if s.target() != min(4, 3+5) {
		t.Fatalf("target uses new min/max: %d", s.target())
	}
}

func TestUpdateTimeoutsAndDefaults(t *testing.T) {
	s, rt, _, _, clk := newTest(t, 0, 2)
	ctx := context.Background()
	if err := s.HandleEvent(ctx, ev(stats(1))); err != nil || rt.Count() != 1 {
		t.Fatal(err)
	}
	clk.Add(20 * time.Minute) // under idle (30m) and lifetime (6h)
	if got := s.timedOut(clk.Now()); len(got) != 0 {
		t.Fatalf("nothing due yet: %+v", got)
	}
	l := *s.live()
	l.Timeouts.MaxLifetime = 10 * time.Minute
	l.Timeouts.RemoveTimeout = 0 // defaulted like New
	s.Update(l)
	if got := s.timedOut(clk.Now()); len(got) != 1 || got[0].which != "lifetime" {
		t.Fatalf("shortened lifetime applies at once: %+v", got)
	}
	if s.removeTimeout() != 30*time.Second {
		t.Fatalf("remove timeout default: %v", s.removeTimeout())
	}
}

func TestBudgetSetLimit(t *testing.T) {
	b := NewBudget(1)
	if !b.TryAcquire("a") || b.TryAcquire("b") {
		t.Fatal("limit 1")
	}
	b.SetLimit(2)
	if !b.TryAcquire("b") || b.Limit() != 2 {
		t.Fatal("raised")
	}
	b.SetLimit(1) // lower: held slots are kept, new ones wait
	if b.Used() != 2 || b.TryAcquire("c") {
		t.Fatal("lowered")
	}
	b.SetLimit(0) // ignored (0 would mean unlimited only at creation)
	if b.Limit() != 1 {
		t.Fatal("0 ignored")
	}
	var nb *Budget
	nb.SetLimit(3)
	if nb.Limit() != 0 {
		t.Fatal("nil budget")
	}
}

var _ = runtime.RunnerSpec{}
