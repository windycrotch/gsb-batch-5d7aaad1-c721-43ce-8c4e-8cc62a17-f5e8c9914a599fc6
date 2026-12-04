package scaler

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Capacity is an amount of the booked resources (rfc GHA-011).
type Capacity struct {
	CPUs     float64
	MemoryMB int64
	DiskMB   int64
}

func (c Capacity) zero() bool { return c.CPUs <= 0 && c.MemoryMB <= 0 && c.DiskMB <= 0 }

func (c Capacity) add(o Capacity) Capacity {
	return Capacity{c.CPUs + o.CPUs, c.MemoryMB + o.MemoryMB, c.DiskMB + o.DiskMB}
}

func (c Capacity) sub(o Capacity) Capacity {
	return Capacity{c.CPUs - o.CPUs, c.MemoryMB - o.MemoryMB, c.DiskMB - o.DiskMB}
}

// short lists the resources where need doesn't fit into free (eps for CPU).
func (need Capacity) short(free Capacity) []string {
	var s []string
	if need.CPUs > 0 && need.CPUs > free.CPUs+1e-9 {
		s = append(s, "cpus")
	}
	if need.MemoryMB > 0 && need.MemoryMB > free.MemoryMB {
		s = append(s, "memory")
	}
	if need.DiskMB > 0 && need.DiskMB > free.DiskMB {
		s = append(s, "disk")
	}
	return s
}

func (c Capacity) String() string {
	return fmt.Sprintf("cpus=%g memoryMB=%d diskMB=%d", c.CPUs, c.MemoryMB, c.DiskMB)
}

// Ledger books every runner's min against the host's allocatable capacity
// across all profiles (rfc GHA-011). A runner holds its booking from the
// decision to start it (or its adoption) until its container is confirmed
// gone, like its Budget slot. Runners without a min book nothing and are
// never gated. A nil *Ledger admits everything.
//
// No starvation: a profile that couldn't start a runner for lack of room
// queues a claim (priority, then first come). While claims wait, a start
// only goes ahead if, after it, every claim ahead of it in the queue would
// still fit once the runners it already waits for (booked before it) are
// gone, counting every runner booked after it: later small runners may use
// room meanwhile, but never the room an earlier big one waits for. Running
// runners are never touched.
type Ledger struct {
	mu     sync.Mutex
	alloc  Capacity
	booked map[string]Capacity // runner key -> min
	// at[key]: when it was booked; a waiting claim counts runners booked
	// after it as taking its room (earlier ones it simply waits out).
	at       map[string]time.Time
	claims   map[string]*claim    // profile -> its oldest waiting claim
	memAvail func() (int64, bool) // MemAvailable in MiB (safety net); nil = skip
	now      func() time.Time
	seq      int
}

type claim struct {
	profile  string
	need     Capacity
	priority int
	since    time.Time
	seq      int
}

// NewLedger returns a ledger for alloc (capacity - reserve). memAvail, if
// set, reports the host's MemAvailable in MiB: a memory booking also needs
// that much really available (things outside the ledger use memory too).
func NewLedger(alloc Capacity, memAvail func() (int64, bool)) *Ledger {
	return &Ledger{alloc: alloc, booked: map[string]Capacity{}, at: map[string]time.Time{},
		claims: map[string]*claim{}, memAvail: memAvail, now: time.Now}
}

// Allocatable returns the capacity runner mins may book.
func (l *Ledger) Allocatable() Capacity {
	if l == nil {
		return Capacity{}
	}
	return l.alloc
}

// Booked returns the sum of all bookings.
func (l *Ledger) Booked() Capacity {
	if l == nil {
		return Capacity{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bookedLocked()
}

func (l *Ledger) bookedLocked() Capacity {
	var s Capacity
	for _, c := range l.booked {
		s = s.add(c)
	}
	return s
}

// Refusal says why a start was deferred.
type Refusal struct {
	Short   []string // resources that don't fit (cpus, memory, disk, memAvailable)
	Need    Capacity
	Free    Capacity
	Blocked string // profile whose waiting claim this start would delay ("" = plain lack of room)
	Holders string // who holds the room (profile=count runners), for the log line
}

func (r *Refusal) Error() string {
	if r.Blocked != "" {
		return fmt.Sprintf("room is reserved for waiting profile %s (need %s, free %s)", r.Blocked, r.Need, r.Free)
	}
	return fmt.Sprintf("not enough %s (need %s, free %s; held by %s)", strings.Join(r.Short, ","), r.Need, r.Free, r.Holders)
}

// TryBook books need for runner key of profile. A key that is already
// booked keeps its booking (idempotent). On refusal the profile's claim is
// queued (or kept) and the reason returned; it is cleared once the profile
// books successfully or Withdraw is called.
func (l *Ledger) TryBook(profile, key string, need Capacity, priority int) *Refusal {
	if l == nil || need.zero() {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.booked[key]; ok {
		return nil
	}
	free := l.alloc.sub(l.bookedLocked())
	if short := need.short(free); len(short) > 0 {
		l.claimLocked(profile, need, priority)
		return &Refusal{Short: short, Need: need, Free: free, Holders: l.holdersLocked()}
	}
	if need.MemoryMB > 0 && l.memAvail != nil {
		if avail, ok := l.memAvail(); ok && avail < need.MemoryMB {
			l.claimLocked(profile, need, priority)
			return &Refusal{Short: []string{"memAvailable"}, Need: need, Free: Capacity{CPUs: free.CPUs, MemoryMB: avail, DiskMB: free.DiskMB},
				Holders: "outside runbox (MemAvailable)"}
		}
	}
	if blocker, short := l.blockedByLocked(profile, need, priority); blocker != "" {
		l.claimLocked(profile, need, priority)
		return &Refusal{Short: short, Need: need, Free: free, Blocked: blocker}
	}
	l.booked[key] = need
	l.at[key] = l.now()
	delete(l.claims, profile)
	return nil
}

// blockedByLocked: the first claim ahead of profile that booking need
// would starve, and what it would run short of. Every claim ahead of us must
// still get its room once the runners it already waits for are gone:
// allocatable minus everything booked after it arrived, minus us. Runners
// booked before it are ignored (it waits them out anyway, so using room
// until they finish costs it nothing).
func (l *Ledger) blockedByLocked(profile string, need Capacity, priority int) (string, []string) {
	mine := l.claims[profile]
	for _, c := range l.orderLocked() {
		if c.profile == profile || (mine != nil && !ahead(c, mine)) || (mine == nil && c.priority < priority) {
			continue
		}
		if short := c.need.short(l.alloc.sub(l.bookedAfterLocked(c.since)).sub(need)); len(short) > 0 {
			return c.profile, short
		}
	}
	return "", nil
}

func (l *Ledger) bookedAfterLocked(t time.Time) Capacity {
	var later Capacity
	for k, b := range l.booked {
		if l.at[k].After(t) {
			later = later.add(b)
		}
	}
	return later
}

// ahead: a is served before b (priority, then first come).
func ahead(a, b *claim) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	return a.seq < b.seq
}

func (l *Ledger) orderLocked() []*claim {
	out := make([]*claim, 0, len(l.claims))
	for _, c := range l.claims {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return ahead(out[i], out[j]) })
	return out
}

func (l *Ledger) claimLocked(profile string, need Capacity, priority int) {
	if c, ok := l.claims[profile]; ok {
		c.need, c.priority = need, priority // keeps its place
		return
	}
	l.seq++
	l.claims[profile] = &claim{profile: profile, need: need, priority: priority, since: l.now(), seq: l.seq}
}

func (l *Ledger) holdersLocked() string {
	n := map[string]int{}
	for k := range l.booked {
		p, _, _ := strings.Cut(k, "/")
		n[p]++
	}
	var parts []string
	for p, c := range n {
		parts = append(parts, fmt.Sprintf("%s=%d", p, c))
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return "nobody"
	}
	return strings.Join(parts, " ")
}

// Force books key without checks (adopted runners already exist).
func (l *Ledger) Force(key string, need Capacity) {
	if l == nil || need.zero() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.booked[key]; !ok {
		l.booked[key] = need
		l.at[key] = time.Time{} // older than any claim
	}
}

// Release frees key's booking (container confirmed gone). Idempotent.
func (l *Ledger) Release(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	delete(l.booked, key)
	delete(l.at, key)
	l.mu.Unlock()
}

// Withdraw drops profile's waiting claim (it no longer wants a runner).
func (l *Ledger) Withdraw(profile string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	delete(l.claims, profile)
	l.mu.Unlock()
}

// Waiting returns since when profile has been waiting for room (zero = not).
func (l *Ledger) Waiting(profile string) time.Time {
	if l == nil {
		return time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c, ok := l.claims[profile]; ok {
		return c.since
	}
	return time.Time{}
}

// Fits reports whether need could ever be booked (need <= allocatable).
func (l *Ledger) Fits(need Capacity) []string {
	if l == nil {
		return nil
	}
	return need.short(l.alloc)
}
