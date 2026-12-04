package main

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

func TestFloors(t *testing.T) {
	for _, c := range []struct {
		min      config.ResourceMin
		shares   int64
		io       uint16
		memLowMB int64
	}{
		{config.ResourceMin{}, 0, 0, 0}, // Docker defaults
		{config.ResourceMin{CPUs: 1}, 1024, 100, 0},
		{config.ResourceMin{CPUs: 12, MemoryMB: 16384}, 12288, 1000, 16384},
		{config.ResourceMin{CPUs: 0.05}, 51, 10, 0}, // io.weight floor 10
	} {
		s, io, m := floors(config.Resources{Min: c.min}, false)
		if s != c.shares || io != c.io || m != c.memLowMB {
			t.Errorf("%+v: got shares=%d io=%d memLow=%d", c.min, s, io, m)
		}
	}
}

// With admission on, a runner without a min still gets explicit (small)
// shares: under sysbox a runtime default would outweigh real guarantees.
func TestFloorsWithAdmissionNoMin(t *testing.T) {
	s, io, _ := floors(config.Resources{}, true)
	if s != 102 || io != 10 {
		t.Fatalf("no-min runner with admission: shares=%d io=%d", s, io)
	}
	if s1, _, _ := floors(config.Resources{Min: config.ResourceMin{CPUs: 1}}, true); s1 <= s {
		t.Fatalf("a 1-CPU min (%d) must outweigh no min (%d)", s1, s)
	}
}

func TestHostCapacityAndLedger(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	res := &config.Resolved{Host: config.HostConfig{
		Capacity: config.HostResources{CPUs: 16, MemoryMB: 65536, DiskMB: 100000},
		Reserve:  config.HostResources{CPUs: 2, MemoryMB: 8192}}}
	if a := hostCapacity(res, log); a != (scaler.Capacity{CPUs: 14, MemoryMB: 57344, DiskMB: 100000}) {
		t.Fatalf("allocatable %+v", a)
	}
	// detected values are positive on any test machine
	if a := hostCapacity(&config.Resolved{}, log); a.CPUs <= 0 {
		t.Fatalf("detected %+v", a)
	}
	prof := func(id string, cpus float64) config.Profile {
		c := config.Default()
		c.Run.Resources.Min.CPUs = cpus
		return config.Profile{ID: id, Config: c}
	}
	res.Profiles = []config.Profile{prof("a", 0)}
	if l, err := newLedger(res, log); l != nil || err != nil {
		t.Fatalf("no min anywhere = no ledger: %v %v", l, err)
	}
	res.Profiles = []config.Profile{prof("a", 4), prof("b", 20)}
	if _, err := newLedger(res, log); err == nil || !strings.Contains(err.Error(), "profile b") || !strings.Contains(err.Error(), "could never start") {
		t.Fatalf("a min above allocatable must fail: %v", err)
	}
	res.Profiles = []config.Profile{prof("a", 4), prof("b", 12)}
	l, err := newLedger(res, log)
	if err != nil || l == nil || l.Allocatable().CPUs != 14 {
		t.Fatalf("ledger: %v %+v", err, l.Allocatable())
	}
	// slice protection only with a min; weight vs system.slice from reserve
	low, w, profLow := slicesProtection(res, l.Allocatable())
	if low != 57344 || w != 700 || profLow != -1 {
		t.Errorf("protection low=%d weight=%d profile=%d", low, w, profLow)
	}
	res.Profiles = []config.Profile{prof("a", 0)}
	if low, w, profLow := slicesProtection(res, l.Allocatable()); low != 0 || w != 0 || profLow != 0 {
		t.Errorf("no min must leave the slices as before: %d %d %d", low, w, profLow)
	}
}
