package main

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/bigbadbyte/runbox/internal/config"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// hostCapacity is host.capacity (0 = detected) minus host.reserve: what
// runner mins may book (rfc GHA-011). Detected: online CPUs, MemTotal, free
// space of the filesystem holding runner disks (the state dir, else Docker's
// root) at start.
func hostCapacity(res *config.Resolved, log *slog.Logger) scaler.Capacity {
	c, r := res.Host.Capacity, res.Host.Reserve
	if c.CPUs <= 0 {
		c.CPUs = float64(goruntime.NumCPU())
	}
	if c.MemoryMB <= 0 {
		c.MemoryMB = memTotalMB()
	}
	if c.DiskMB <= 0 {
		for _, d := range []string{stateDirOr("/var/lib/runbox"), "/var/lib/docker", "/"} {
			if n, ok := freeDiskMB(d); ok {
				c.DiskMB = n
				break
			}
		}
	}
	alloc := scaler.Capacity{CPUs: c.CPUs - r.CPUs, MemoryMB: c.MemoryMB - r.MemoryMB, DiskMB: c.DiskMB - r.DiskMB}
	if log != nil && alloc != (scaler.Capacity{}) && (alloc.CPUs < 0 || alloc.MemoryMB < 0 || alloc.DiskMB < 0) {
		log.Warn("host.reserve exceeds host.capacity; nothing is bookable for that resource",
			"capacity", fmt.Sprintf("cpus=%g memoryMB=%d diskMB=%d", c.CPUs, c.MemoryMB, c.DiskMB),
			"reserve", fmt.Sprintf("cpus=%g memoryMB=%d diskMB=%d", r.CPUs, r.MemoryMB, r.DiskMB))
	}
	alloc.CPUs, alloc.MemoryMB, alloc.DiskMB = max(0, alloc.CPUs), max(0, alloc.MemoryMB), max(0, alloc.DiskMB)
	return alloc
}

// memTotalMB / memAvailableMB read /proc/meminfo (0, false if unreadable).
func memTotalMB() int64 { n, _ := meminfo("MemTotal:"); return n }

func memAvailableMB() (int64, bool) { return meminfo("MemAvailable:") }

func meminfo(key string) (int64, bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) >= 2 && f[0] == key {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			return kb / 1024, err == nil
		}
	}
	return 0, false
}

func freeDiskMB(dir string) (int64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize) >> 20, true
}

// needOf is what one runner of a profile books (its min).
func needOf(r config.Resources) scaler.Capacity {
	return scaler.Capacity{CPUs: r.Min.CPUs, MemoryMB: r.Min.MemoryMB, DiskMB: r.Min.DiskMB}
}

// newLedger builds the shared ledger, or nil when no profile has a min
// (admission off; starts exactly as before). Fails when a profile's min can
// never fit; warns when all warm runners' mins don't fit together.
func newLedger(res *config.Resolved, log *slog.Logger) (*scaler.Ledger, error) {
	any := false
	for _, p := range res.Profiles {
		any = any || p.Config.Run.Resources.Guaranteed()
	}
	if !any {
		return nil, nil
	}
	alloc := hostCapacity(res, log)
	var warm scaler.Capacity
	for _, p := range res.Profiles {
		need := needOf(p.Config.Run.Resources)
		if short := needShort(need, alloc); len(short) > 0 {
			return nil, fmt.Errorf("profile %s: runner.resources.min (%s) exceeds what the host can give runners (%s) in %s; it could never start a runner (lower min, or raise host.capacity / lower host.reserve)",
				p.ID, need, alloc, strings.Join(short, ","))
		}
		for i := 0; i < p.MinRunners; i++ {
			warm = scaler.Capacity{CPUs: warm.CPUs + need.CPUs, MemoryMB: warm.MemoryMB + need.MemoryMB, DiskMB: warm.DiskMB + need.DiskMB}
		}
	}
	if short := needShort(warm, alloc); len(short) > 0 {
		log.Warn("the mins of all warm runners (minRunners) don't fit together; some will wait", "warm", warm.String(), "allocatable", alloc.String(), "short", strings.Join(short, ","))
	}
	log.Info("admission on", "allocatable", alloc.String())
	return scaler.NewLedger(alloc, memAvailableMB), nil
}

func needShort(need, free scaler.Capacity) []string {
	var s []string
	if need.CPUs > free.CPUs+1e-9 {
		s = append(s, "cpus")
	}
	if need.MemoryMB > free.MemoryMB {
		s = append(s, "memory")
	}
	if need.DiskMB > free.DiskMB {
		s = append(s, "disk")
	}
	return s
}

var bfqWarnOnce sync.Once

// bfqAvailable reports whether io.bfq.weight exists for containers: some
// block device uses the bfq scheduler (cgroup files appear only then).
func bfqAvailable() bool {
	m, _ := filepath.Glob("/sys/block/*/queue/scheduler")
	for _, f := range m {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), "[bfq]") {
			return true
		}
	}
	return false
}
