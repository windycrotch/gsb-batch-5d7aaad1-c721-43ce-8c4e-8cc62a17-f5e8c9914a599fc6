package clonevol

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

const gib = int64(1) << 30

func parseGiB(s string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSuffix(s, "GiB"), 10, 64)
	return n * gib, err
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]Level{"": {}, "5GiB": {Bytes: 5 * gib, set: true}, "20%": {Percent: 20, set: true}, " 2.5% ": {Percent: 2.5, set: true}} {
		got, err := ParseLevel(in, parseGiB)
		if err != nil || got != want {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"0%", "100%", "x%", "lots", "0GiB"} {
		if _, err := ParseLevel(bad, parseGiB); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The owner's numbers, counted on top of the 1 GiB slack: reserve =
// min(5 GiB, 20% of size), warn 20%, resume at 1.5 x the reserve.
func TestDefaults(t *testing.T) {
	for size, want := range map[int64]Thresholds{
		581 * gib: {Warn: gib + 581*gib/5, Reserve: 6 * gib, Resume: gib + 5*gib + 5*gib/2, Slack: gib},
		200 * gib: {Warn: 41 * gib, Reserve: 6 * gib, Resume: gib + 5*gib + 5*gib/2, Slack: gib},
		20 * gib:  {Warn: 5 * gib, Reserve: 5 * gib, Resume: 7 * gib, Slack: gib},
		2 * gib:   {Warn: gib + 2*gib/5, Reserve: gib + 2*gib/5, Resume: gib + 2*gib/5 + gib/5, Slack: gib},
	} {
		if got := (SpacePolicy{}).For(size); got != want {
			t.Errorf("size %d GiB: %+v, want %+v", size/gib, got, want)
		}
	}
	p := SpacePolicy{Reserve: Level{Percent: 10, set: true}, Slack: Level{Bytes: 2 * gib, set: true}, Warn: Level{Bytes: 3 * gib, set: true}}
	if got := p.For(100 * gib); got.Reserve != 12*gib || got.Slack != 2*gib || got.Warn != 12*gib {
		t.Fatalf("configured (warn raised to the reserve, both on top of the slack): %+v", got)
	}
	// regression (live, 12 GiB pool): at the reserve, the whole slack and
	// more than a runner's pull are still free
	if got := (SpacePolicy{}).For(12 * gib); got.Reserve-got.Slack < 2*gib {
		t.Fatalf("12 GiB pool: reserve part %d MiB", (got.Reserve-got.Slack)>>20)
	}
}

// Hysteresis per layer; any short layer closes; an unreadable layer keeps
// its state.
func TestSpaceHysteresis(t *testing.T) {
	poolFree, hostFree := 100*gib, 400*gib
	var hostErr error
	s := NewSpace(SpacePolicy{},
		Layer{Name: "pool", Stat: func() (int64, int64, error) { return 200 * gib, poolFree, nil }},
		Layer{Name: "host", Stat: func() (int64, int64, error) { return 581 * gib, hostFree, hostErr }})
	step := func(pf, hf int64) (bool, string) { poolFree, hostFree = pf, hf; s.Check(); return s.Short() }
	if short, _ := step(100*gib, 400*gib); short {
		t.Fatal("plenty")
	}
	if short, l := step(5*gib, 400*gib); !short || l != "pool" {
		t.Fatalf("pool below reserve (6 GiB): %v %s", short, l)
	}
	if short, _ := step(7*gib, 400*gib); !short {
		t.Fatal("above reserve but below resume (8.5 GiB): still short")
	}
	if short, _ := step(9*gib, 400*gib); short {
		t.Fatal("above resume: open")
	}
	if short, l := step(100*gib, 3*gib); !short || l != "host" {
		t.Fatalf("host layer: %v %s", short, l)
	}
	hostErr = errors.New("statfs: EIO")
	if short, _ := step(100*gib, 400*gib); !short {
		t.Fatal("unreadable layer keeps its state")
	}
	st := s.Check()
	if st[1].Err == nil || !st[0].Warn == (100*gib < 40*gib) {
		t.Fatalf("states %+v", st)
	}
	hostErr = nil
	if short, _ := step(30*gib, 400*gib); short {
		t.Fatal("readable again, above resume")
	}
	if st := s.Check(); !st[0].Warn || st[0].Short {
		t.Fatalf("30 of 200 GiB: below warn (41), above reserve: %+v", st[0])
	}
}

func TestSpaceRoom(t *testing.T) {
	s := NewSpace(SpacePolicy{}, Layer{Name: "pool", Stat: func() (int64, int64, error) { return 200 * gib, 20 * gib, nil }})
	if !s.Room(100 * gib) {
		t.Fatal("unknown before the first check: not refused")
	}
	s.Check()
	if !s.Room(10*gib) || s.Room(15*gib) {
		t.Fatal("20 GiB free, reserve 6: 10 fits, 15 does not")
	}
}
