package scaler

import (
	"fmt"
	"testing"
	"time"
)

func testLedger(cpus float64, memMB int64) (*Ledger, *time.Time) {
	l := NewLedger(Capacity{CPUs: cpus, MemoryMB: memMB, DiskMB: 1 << 20}, nil)
	now := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { now = now.Add(time.Millisecond); return now }
	return l, &now
}

func TestLedgerBooksUntilFull(t *testing.T) {
	l, _ := testLedger(16, 64<<10)
	small := Capacity{CPUs: 4, MemoryMB: 8192}
	for i := 0; i < 4; i++ {
		if r := l.TryBook("normal", fmt.Sprint("normal/r", i), small, 0); r != nil {
			t.Fatalf("runner %d: %v", i, r)
		}
	}
	r := l.TryBook("normal", "normal/r4", small, 0)
	if r == nil || r.Short[0] != "cpus" {
		t.Fatalf("5th 4-CPU runner on 16 CPUs must be refused for cpus: %v", r)
	}
	if got := l.Booked(); got.CPUs != 16 || got.MemoryMB != 32768 {
		t.Errorf("booked %v", got)
	}
	l.Release("normal/r0")
	l.Release("normal/r0") // idempotent
	if r := l.TryBook("normal", "normal/r4", small, 0); r != nil {
		t.Errorf("room after release: %v", r)
	}
	if r := l.TryBook("normal", "normal/r4", small, 0); r != nil {
		t.Errorf("rebooking the same key must be a no-op: %v", r)
	}
}

func TestLedgerNoMinNeverGated(t *testing.T) {
	l, _ := testLedger(1, 1024)
	for i := 0; i < 50; i++ {
		if r := l.TryBook("p", fmt.Sprint("p/r", i), Capacity{}, 0); r != nil {
			t.Fatal(r)
		}
	}
	if !l.Booked().zero() {
		t.Error("runners without min booked something")
	}
	var nilL *Ledger
	if nilL.TryBook("p", "k", Capacity{CPUs: 99}, 0) != nil {
		t.Error("nil ledger must admit")
	}
}

// The RFC case: a stream of small jobs can't delay a waiting heavy job
// indefinitely. 16 CPUs, normal runners 4 CPUs each, heavy needs 12.
func TestLedgerHeavyNotStarved(t *testing.T) {
	l, _ := testLedger(16, 1<<20)
	small, heavy := Capacity{CPUs: 4}, Capacity{CPUs: 12}
	for i := 0; i < 4; i++ {
		_ = l.TryBook("normal", fmt.Sprint("normal/r", i), small, 0)
	}
	// heavy arrives, no room: it queues
	if r := l.TryBook("heavy", "heavy/h", heavy, 0); r == nil {
		t.Fatal("heavy must wait")
	}
	// one small finishes: a new small may take that room, because heavy
	// still gets its 12 once the 3 older ones are gone (16 - 4 = 12)
	l.Release("normal/r0")
	if r := l.TryBook("normal", "normal/r9", small, 0); r != nil {
		t.Fatalf("r9 leaves heavy its room, must start: %v", r)
	}
	// another finishes: a second new small would leave heavy only 8: refused,
	// however many small jobs keep coming
	l.Release("normal/r1")
	for i := 0; i < 5; i++ {
		r := l.TryBook("normal", fmt.Sprint("normal/n", i), small, 0)
		if r == nil || r.Blocked != "heavy" {
			t.Fatalf("small runner %d must leave the room to the waiting heavy one: %v", i, r)
		}
	}
	// the rest of the older ones finish: heavy fits (16 - r9 = 12)
	l.Release("normal/r2")
	l.Release("normal/r3")
	if r := l.TryBook("heavy", "heavy/h", heavy, 0); r != nil {
		t.Fatalf("heavy must start once its room is free: %v", r)
	}
	if !l.Waiting("heavy").IsZero() {
		t.Error("claim kept after booking")
	}
	// heavy no longer waits: only plain lack of room now (16-12-4 = 0)
	if r := l.TryBook("normal", "normal/n0", small, 0); r == nil || r.Blocked != "" {
		t.Fatalf("only plain lack of room now: %v", r)
	}
}

func TestLedgerSmallUsesSpareRoomWhileHeavyWaits(t *testing.T) {
	l, _ := testLedger(16, 1<<20)
	small := Capacity{CPUs: 2}
	_ = l.TryBook("normal", "normal/a", Capacity{CPUs: 4}, 0)
	_ = l.TryBook("normal", "normal/b", Capacity{CPUs: 4}, 0)
	_ = l.TryBook("normal", "normal/c", Capacity{CPUs: 4}, 0)
	if l.TryBook("heavy", "heavy/h", Capacity{CPUs: 12}, 0) == nil {
		t.Fatal("heavy must wait (4 free)")
	}
	// heavy will get 16 - (later bookings) once a,b,c are gone: a 2-CPU
	// small leaves 14 >= 12, so it may start; a second one too (12); a
	// third (10 left) not
	if r := l.TryBook("normal", "normal/s1", small, 0); r != nil {
		t.Fatalf("s1: %v", r)
	}
	if r := l.TryBook("normal", "normal/s2", small, 0); r != nil {
		t.Fatalf("s2: %v", r)
	}
	l.Release("normal/a") // room for a third small, but that would eat heavy's room
	if r := l.TryBook("normal", "normal/s3", small, 0); r == nil || r.Blocked != "heavy" {
		t.Fatalf("s3 must be refused for heavy: %v", r)
	}
}

func TestLedgerPriority(t *testing.T) {
	l, _ := testLedger(8, 1<<20)
	_ = l.TryBook("x", "x/r", Capacity{CPUs: 8}, 0)
	// low waits first, high second: high is ahead
	_ = l.TryBook("low", "low/r", Capacity{CPUs: 6}, 0)
	_ = l.TryBook("high", "high/r", Capacity{CPUs: 6}, 5)
	l.Release("x/r")
	if r := l.TryBook("low", "low/r", Capacity{CPUs: 6}, 0); r == nil || r.Blocked != "high" {
		t.Fatalf("low must yield to the higher-priority waiter: %v", r)
	}
	if r := l.TryBook("high", "high/r", Capacity{CPUs: 6}, 5); r != nil {
		t.Fatalf("high: %v", r)
	}
	// FIFO among equals keeps the place on re-claim
	l2, _ := testLedger(8, 1<<20)
	_ = l2.TryBook("x", "x/r", Capacity{CPUs: 8}, 0)
	_ = l2.TryBook("a", "a/r", Capacity{CPUs: 6}, 0)
	_ = l2.TryBook("b", "b/r", Capacity{CPUs: 6}, 0)
	_ = l2.TryBook("a", "a/r", Capacity{CPUs: 6}, 0) // retry keeps a first
	l2.Release("x/r")
	if r := l2.TryBook("b", "b/r", Capacity{CPUs: 6}, 0); r == nil || r.Blocked != "a" {
		t.Fatalf("b must wait for a (first come): %v", r)
	}
}

func TestLedgerAdoptionAndWithdraw(t *testing.T) {
	l, _ := testLedger(8, 1<<20)
	l.Force("p/adopted", Capacity{CPUs: 6})
	if r := l.TryBook("q", "q/r", Capacity{CPUs: 4}, 0); r == nil {
		t.Fatal("adopted runner's booking must count")
	}
	if l.Waiting("q").IsZero() {
		t.Fatal("q should be waiting")
	}
	l.Withdraw("q")
	if !l.Waiting("q").IsZero() {
		t.Error("withdrawn claim still waiting")
	}
	if got := l.Fits(Capacity{CPUs: 9}); len(got) != 1 || got[0] != "cpus" {
		t.Errorf("Fits: %v", got)
	}
}

func TestLedgerMemAvailableSafetyNet(t *testing.T) {
	avail := int64(4096)
	l := NewLedger(Capacity{CPUs: 16, MemoryMB: 65536}, func() (int64, bool) { return avail, true })
	r := l.TryBook("p", "p/r", Capacity{MemoryMB: 8192}, 0)
	if r == nil || r.Short[0] != "memAvailable" {
		t.Fatalf("booking more than MemAvailable must be refused: %v", r)
	}
	avail = 16384
	if r := l.TryBook("p", "p/r", Capacity{MemoryMB: 8192}, 0); r != nil {
		t.Fatal(r)
	}
	// CPU-only bookings don't consult MemAvailable
	avail = 0
	if r := l.TryBook("p", "p/c", Capacity{CPUs: 1}, 0); r != nil {
		t.Fatal(r)
	}
}
