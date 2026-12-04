// Package resources reads what a runner container consumes (rfc GHA-008):
// cgroup v2 CPU/memory/IO/pressure, its network namespace's interface
// counters, and disk usage of its writable layer and its own Docker data.
//
// Everything is read from host files; no Docker API calls on the hot path.
// Linux only (cgroup v2); on other systems Read returns ErrUnsupported.
package resources

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// ErrUnsupported is returned where cgroup v2 is not available.
var ErrUnsupported = errors.New("resource metrics need cgroup v2 (Linux)")

// Sample is one reading of a container.
type Sample struct {
	CPUUserSec, CPUSystemSec, CPUThrottledSec float64
	CPULimitCores                             float64 // 0 = unlimited
	// Pressure stall totals in seconds: resource -> kind ("some"/"full").
	Pressure map[string]map[string]float64
	Memory   map[string]float64 // anon, file, kernel, sock, shmem (bytes)
	MemPeak  float64
	MemLimit float64 // 0 = unlimited
	OOMKills float64
	// IO per block device name: op ("read"/"write") -> bytes / ops.
	IOBytes, IOOps map[string]map[string]float64
	// Network across the container's interfaces except lo.
	NetBytes, NetPackets, NetErrors map[string]float64 // direction rx/tx
}

// Reader reads samples; Root is the cgroup v2 mount, Proc the procfs root
// (both overridable for tests).
type Reader struct {
	Root string // default /sys/fs/cgroup
	Proc string // default /proc
	// devNames maps "major:minor" to a device name (from /proc/partitions).
	devNames map[string]string
	// dirs caches container id -> cgroup dir found outside system.slice
	// (runners in runbox-runners*.slice; rfc GHA-009/GHA-011).
	mu   sync.Mutex
	dirs map[string]string
}

// NewReader returns a reader for the host.
func NewReader() *Reader { return &Reader{Root: "/sys/fs/cgroup", Proc: "/proc"} }

// CgroupDir returns the cgroup v2 directory of a Docker container (systemd
// cgroup driver: <parent slice>/docker-<id>.scope). Runners without a slice
// are in system.slice; with limits.* or a resources.min they are in
// runbox.slice/runbox-runners.slice/runbox-runners-<profile>.slice (or gha-, 0.2x). Found paths are
// cached; a container not found anywhere gets the system.slice path (Read
// then reports it as gone).
func (r *Reader) CgroupDir(containerID string) string {
	scope := "docker-" + containerID + ".scope"
	def := filepath.Join(r.Root, "system.slice", scope)
	if _, err := os.Stat(def); err == nil && !r.isHostRunner(containerID) {
		return def
	}
	r.mu.Lock()
	if d, ok := r.dirs[containerID]; ok {
		r.mu.Unlock()
		if _, err := os.Stat(d); err == nil {
			return d
		}
		r.mu.Lock()
		delete(r.dirs, containerID)
	}
	r.mu.Unlock()
	// runner slices (slicePatterns);
	// host runners (rfc GHA-017) are units named after their holder's id
	var matches []string
	for _, unit := range []string{HostUnit(containerID) + ".service", LegacyHostUnit(containerID) + ".service", scope} { // a host runner's unit before its holder's scope
		for _, pat := range slicePatterns(r.Root, unit) {
			m, _ := filepath.Glob(pat)
			matches = append(matches, m...)
		}
	}
	if len(matches) == 0 {
		return def
	}
	r.mu.Lock()
	if r.dirs == nil {
		r.dirs = map[string]string{}
	}
	r.dirs[containerID] = matches[0]
	r.mu.Unlock()
	return matches[0]
}

// isHostRunner: containerID is a host runner's holder (its unit exists
// somewhere); its own scope is idle, the runner's processes are the unit's.
func (r *Reader) isHostRunner(containerID string) bool {
	for _, unit := range []string{HostUnit(containerID) + ".service", LegacyHostUnit(containerID) + ".service"} {
		for _, pat := range slicePatterns(r.Root, unit) {
			if m, _ := filepath.Glob(pat); len(m) > 0 {
				return true
			}
		}
	}
	return false
}

// slicePatterns: where a unit's cgroup can be. systemd nests slices by
// dashes: runbox.slice/runbox-runners.slice/runbox-runners-<p>.slice
// (gha.slice/gha-runners.slice/... for runners started by 0.2x).
func slicePatterns(root, unit string) []string {
	out := []string{filepath.Join(root, "system.slice", unit)}
	for _, b := range []string{"runbox", "gha"} {
		out = append(out, filepath.Join(root, b+".slice", b+"-runners.slice", unit),
			filepath.Join(root, b+".slice", b+"-runners.slice", b+"-runners-*.slice", unit))
	}
	return out
}

// HostUnit is the systemd unit (without suffix) of the host runner whose
// network holder container is containerID (rfc GHA-017).
func HostUnit(containerID string) string {
	if len(containerID) > 12 {
		containerID = containerID[:12]
	}
	return "runbox-host-runner-" + containerID
}

// LegacyHostUnit is the unit name 0.2x gave a host runner: runners started
// before an upgrade keep it until they are removed (rfc RBX-001).
func LegacyHostUnit(containerID string) string {
	return "gha-" + HostUnit(containerID)[len("runbox-"):]
}

// Read samples a container by its cgroup dir and init pid (pid 0 = no net).
func (r *Reader) Read(cgdir string, pid int) (*Sample, error) {
	if _, err := os.Stat(filepath.Join(cgdir, "cpu.stat")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, e2 := os.Stat(filepath.Join(r.Root, "cgroup.controllers")); e2 != nil {
				return nil, ErrUnsupported
			}
		}
		return nil, err
	}
	s := &Sample{Pressure: map[string]map[string]float64{}, Memory: map[string]float64{},
		IOBytes: map[string]map[string]float64{}, IOOps: map[string]map[string]float64{},
		NetBytes: map[string]float64{}, NetPackets: map[string]float64{}, NetErrors: map[string]float64{}}
	kv := func(file string) map[string]float64 { return readKV(filepath.Join(cgdir, file)) }
	cpu := kv("cpu.stat")
	s.CPUUserSec = cpu["user_usec"] / 1e6
	s.CPUSystemSec = cpu["system_usec"] / 1e6
	s.CPUThrottledSec = cpu["throttled_usec"] / 1e6
	if b, err := os.ReadFile(filepath.Join(cgdir, "cpu.max")); err == nil {
		f := strings.Fields(string(b))
		if len(f) == 2 && f[0] != "max" {
			q, _ := strconv.ParseFloat(f[0], 64)
			p, _ := strconv.ParseFloat(f[1], 64)
			if p > 0 {
				s.CPULimitCores = q / p
			}
		}
	}
	for _, res := range []string{"cpu", "memory", "io"} {
		s.Pressure[res] = readPressure(filepath.Join(cgdir, res+".pressure"))
	}
	mem := kv("memory.stat")
	for _, k := range []string{"anon", "file", "kernel", "sock", "shmem"} {
		s.Memory[k] = mem[k]
	}
	s.MemPeak = readNum(filepath.Join(cgdir, "memory.peak"))
	s.MemLimit = readNum(filepath.Join(cgdir, "memory.max")) // "max" -> 0
	s.OOMKills = kv("memory.events")["oom_kill"]
	r.readIO(filepath.Join(cgdir, "io.stat"), s)
	if pid > 0 {
		r.readNet(pid, s)
	}
	return s, nil
}

// readKV parses "key value" lines.
func readKV(path string) map[string]float64 {
	m := map[string]float64{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			m[k] = n
		}
	}
	return m
}

func readNum(path string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return 0 // "max"
	}
	return n
}

// readPressure parses PSI ("some ... total=<usec>", "full ... total=<usec>").
func readPressure(path string) map[string]float64 {
	out := map[string]float64{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, x := range f[1:] {
			if v, ok := strings.CutPrefix(x, "total="); ok {
				if n, err := strconv.ParseFloat(v, 64); err == nil {
					out[f[0]] = n / 1e6
				}
			}
		}
	}
	return out
}

func (r *Reader) devName(majmin string) string {
	if r.devNames == nil {
		r.devNames = map[string]string{}
		if b, err := os.ReadFile(filepath.Join(r.Proc, "partitions")); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				f := strings.Fields(l)
				if len(f) == 4 && f[0] != "major" {
					r.devNames[f[0]+":"+f[1]] = f[3]
				}
			}
		}
	}
	if n, ok := r.devNames[majmin]; ok {
		return n
	}
	return majmin
}

// readIO parses io.stat: "8:0 rbytes=.. wbytes=.. rios=.. wios=.. ...".
func (r *Reader) readIO(path string, s *Sample) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		dev := r.devName(f[0])
		by := map[string]float64{}
		ops := map[string]float64{}
		for _, x := range f[1:] {
			k, v, ok := strings.Cut(x, "=")
			if !ok {
				continue
			}
			n, _ := strconv.ParseFloat(v, 64)
			switch k {
			case "rbytes":
				by["read"] = n
			case "wbytes":
				by["write"] = n
			case "rios":
				ops["read"] = n
			case "wios":
				ops["write"] = n
			}
		}
		s.IOBytes[dev], s.IOOps[dev] = by, ops
	}
}

// readNet sums /proc/<pid>/net/dev over interfaces except lo.
func (r *Reader) readNet(pid int, s *Sample) {
	b, err := os.ReadFile(filepath.Join(r.Proc, strconv.Itoa(pid), "net", "dev"))
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		iface, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(iface) == "lo" {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 16 {
			continue
		}
		n := func(i int) float64 { v, _ := strconv.ParseFloat(f[i], 64); return v }
		s.NetBytes["rx"] += n(0)
		s.NetPackets["rx"] += n(1)
		s.NetErrors["rx"] += n(2)
		s.NetBytes["tx"] += n(8)
		s.NetPackets["tx"] += n(9)
		s.NetErrors["tx"] += n(10)
	}
}

// DirSize returns the bytes allocated under dir (not following symlinks,
// staying on one filesystem). Missing dir = 0.
func DirSize(dir string) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	dev := st.Dev
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // vanished while walking: skip
		}
		var s syscall.Stat_t
		if syscall.Lstat(p, &s) != nil {
			return nil
		}
		if s.Dev != dev {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		total += s.Blocks * 512
		return nil
	})
	return total, err
}

// String renders a short summary (logs).
func (s *Sample) String() string {
	return fmt.Sprintf("cpu user=%.1fs sys=%.1fs mem anon=%.0f peak=%.0f", s.CPUUserSec, s.CPUSystemSec, s.Memory["anon"], s.MemPeak)
}
