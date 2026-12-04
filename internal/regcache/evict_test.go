package regcache

import (
	"bytes"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func putBlob(t *testing.T, s *Store, repo string, size int, seed byte) string {
	t.Helper()
	b := bytes.Repeat([]byte{seed}, size)
	dg := digestOf(b)
	w := s.NewBlobWriter(dg, repo, nil)
	_, _ = w.Write(b)
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	return dg
}

func storeWithClock(t *testing.T) (*Store, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	s, err := OpenStore(t.TempDir(), clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s, clk
}

// has reports whether dg is stored (index, incl. objects being read; Snapshot
// deliberately omits those).
func has(s *Store, dg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.idx[dg]
	return ok
}

func TestSweepLRUToLowWater(t *testing.T) {
	s, clk := storeWithClock(t)
	var dgs []string
	for i := 0; i < 10; i++ { // 10 x 100 B, used 1000 B
		dgs = append(dgs, putBlob(t, s, "docker.io/lib/a", 100, byte(i)))
		clk.Add(time.Minute)
	}
	// touch the 3 oldest: they become most recently used
	for _, d := range dgs[:3] {
		f, _, rel, ok := s.OpenBlob(d, "")
		if !ok {
			t.Fatal("open")
		}
		f.Close()
		rel()
		clk.Add(time.Second)
	}
	p := Policy{Limit: 1000, HighWater: 90, LowWater: 50, Strategy: EvictLRU}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	res := NewEvictor(s, p, clk.Now).Sweep()
	if res.After > 500 || res.Removed != 5 {
		t.Fatalf("want down to <=500 B with 5 removals, got %+v", res)
	}
	for _, d := range dgs[:3] {
		if !has(s, d) {
			t.Fatal("recently used blob evicted under lru")
		}
	}
}

func TestSweepOldestIgnoresUse(t *testing.T) {
	s, clk := storeWithClock(t)
	var dgs []string
	for i := 0; i < 10; i++ {
		dgs = append(dgs, putBlob(t, s, "docker.io/lib/a", 100, byte(i)))
		clk.Add(time.Minute)
	}
	f, _, rel, _ := s.OpenBlob(dgs[0], "")
	f.Close()
	rel()
	p := Policy{Limit: 1000, HighWater: 90, LowWater: 80, Strategy: EvictOldest}
	_ = p.Validate()
	NewEvictor(s, p, clk.Now).Sweep()
	if has(s, dgs[0]) || has(s, dgs[1]) || !has(s, dgs[2]) {
		t.Fatal("oldest strategy must evict first-stored first regardless of use")
	}
}

func TestSweepTTL(t *testing.T) {
	s, clk := storeWithClock(t)
	old := putBlob(t, s, "ghcr.io/x/y", 100, 1)
	clk.Add(48 * time.Hour)
	fresh := putBlob(t, s, "ghcr.io/x/y", 100, 2)
	p := Policy{Strategy: EvictTTL, MaxAge: 24 * time.Hour}
	_ = p.Validate()
	res := NewEvictor(s, p, clk.Now).Sweep()
	if has(s, old) || !has(s, fresh) || res.Removed != 1 {
		t.Fatalf("ttl: %+v", res)
	}
}

func TestSweepBelowHighWaterDoesNothing(t *testing.T) {
	s, clk := storeWithClock(t)
	for i := 0; i < 8; i++ {
		putBlob(t, s, "docker.io/lib/a", 100, byte(i))
	}
	p := Policy{Limit: 1000, Strategy: EvictLRU}
	_ = p.Validate()
	if res := NewEvictor(s, p, clk.Now).Sweep(); res.Removed != 0 {
		t.Fatalf("80%% < 90%% high water, nothing to do: %+v", res)
	}
}

func TestSweepExcludesAndSkipsOpenBlobs(t *testing.T) {
	s, clk := storeWithClock(t)
	keep := putBlob(t, s, "docker.io/library/alpine", 400, 1)
	clk.Add(time.Minute)
	open := putBlob(t, s, "docker.io/lib/b", 300, 2)
	clk.Add(time.Minute)
	other := putBlob(t, s, "docker.io/lib/c", 300, 3)
	f, _, rel, _ := s.OpenBlob(open, "")
	defer func() { f.Close(); rel() }()
	p := Policy{Limit: 1000, HighWater: 90, LowWater: 10, Strategy: EvictOldest,
		Exclude: []*regexp.Regexp{regexp.MustCompile(`^docker\.io/library/alpine$`)}}
	_ = p.Validate()
	NewEvictor(s, p, clk.Now).Sweep()
	if !has(s, keep) {
		t.Fatal("excluded repo evicted")
	}
	if !has(s, open) {
		t.Fatal("blob being read evicted")
	}
	if has(s, other) {
		t.Fatal("non-excluded, idle blob should be evicted")
	}
}

func TestHardCapRoom(t *testing.T) {
	s, clk := storeWithClock(t)
	putBlob(t, s, "r/x", 900, 1)
	e := NewEvictor(s, Policy{Limit: 1000, HardCap: true}, clk.Now)
	if !e.Room(100) || e.Room(101) {
		t.Fatal("hard cap must allow exactly up to the limit")
	}
	soft := NewEvictor(s, Policy{Limit: 1000}, clk.Now)
	if !soft.Room(1 << 30) {
		t.Fatal("soft cap never refuses")
	}
	// writer under a full hard cap: stream continues, nothing stored
	b := bytes.Repeat([]byte{9}, 500)
	w := s.NewBlobWriter(digestOf(b), "r/x", e.Room)
	if n, err := w.Write(b); n != len(b) || err != nil {
		t.Fatal("writer must accept the stream")
	}
	if err := w.Commit(); err != ErrFull {
		t.Fatalf("want ErrFull, got %v", err)
	}
	if s.Used() != 900 {
		t.Fatalf("used=%d", s.Used())
	}
}

// An orphan layer (no cached image lists it) goes after the default TTL; a
// layer of an image that is still in use stays (rfc GHA-010: whole images).
func TestUnreferencedBlobGC(t *testing.T) {
	s, clk := storeWithClock(t)
	layer := putBlob(t, s, "r/x", 100, 1)
	orphan := putBlob(t, s, "r/x", 100, 2)
	man := []byte(fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":"%s"},"layers":[{"digest":"%s"}]}`, layer, layer))
	if err := s.PutManifest(digestOf(man), "application/vnd.oci.image.manifest.v1+json", "r/x", man, nil); err != nil {
		t.Fatal(err)
	}
	clk.Add(800 * time.Hour)
	_, _, _ = s.Manifest(digestOf(man), "r/x") // the image is pulled again: its TTL restarts
	p := Policy{Strategy: EvictLRU, MaxAge: 720 * time.Hour}
	_ = p.Validate()
	res := NewEvictor(s, p, clk.Now).Sweep()
	if has(s, orphan) || !has(s, layer) || res.Reason != "unreferenced" {
		t.Fatalf("gc: %+v layer=%v orphan=%v", res, has(s, layer), has(s, orphan))
	}
}

func TestPolicyValidate(t *testing.T) {
	for _, p := range []Policy{{Strategy: "random"}, {HighWater: 80, LowWater: 80}, {HighWater: 101, LowWater: 50}, {Limit: -1}} {
		if err := p.Validate(); err == nil {
			t.Errorf("want error for %+v", p)
		}
	}
	p := Policy{}
	if err := p.Validate(); err != nil || p.HighWater != 90 || p.LowWater != 80 || p.Strategy != EvictLRU || p.MaxAge != 720*time.Hour {
		t.Fatalf("defaults: %+v %v", p, err)
	}
}

func TestDecideLimit(t *testing.T) {
	const G = int64(1 << 30)
	cases := []struct {
		conf, total, free, want int64
		src                     string
	}{
		{0, 581 * G, 447 * G, 50 * G, "fixed"},           // bbb-invoices: 50G < 174G < 223G
		{0, 100 * G, 90 * G, 30 * G, "percent-of-total"}, // 30% of 100G
		{0, 500 * G, 40 * G, 20 * G, "percent-of-free"},  // 50% of 40G free
		{10 * G, 500 * G, 1 * G, 10 * G, "configured"},   // configured always wins
		{0, 0, 0, 50 * G, "fixed"},                       // unknown fs sizes
	}
	for _, c := range cases {
		d := DecideLimit(c.conf, c.total, c.free)
		if d.Limit != c.want || d.Source != c.src {
			t.Errorf("DecideLimit(%d,%d,%d) = %d %s, want %d %s; %s", c.conf, c.total, c.free, d.Limit, d.Source, c.want, c.src, d)
		}
	}
	if s := DecideLimit(0, 581*G, 447*G).String(); s == "" {
		t.Fatal("empty decision string")
	}
}

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "0": 0, "1500": 1500, "50GiB": 50 << 30, "512MiB": 512 << 20, "10G": 10e9, "1.5TiB": 3 << 39, "2KB": 2000} {
		if got, err := ParseBytes(in); err != nil || got != want {
			t.Errorf("ParseBytes(%q)=%d,%v want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"lots", "-5G", "5 pebibytes"} {
		if _, err := ParseBytes(bad); err == nil {
			t.Errorf("ParseBytes(%q): want error", bad)
		}
	}
}

// rfc GHA-007: a single blob larger than the remaining room is not stored,
// even though each chunk alone would fit at the start.
func TestHardCapSingleOversizeBlob(t *testing.T) {
	s, clk := storeWithClock(t)
	e := NewEvictor(s, Policy{Limit: 1000, HardCap: true}, clk.Now)
	big := bytes.Repeat([]byte{7}, 5000)
	w := s.NewBlobWriter(digestOf(big), "r/x", e.Room)
	for i := 0; i < len(big); i += 100 {
		if n, err := w.Write(big[i : i+100]); n != 100 || err != nil {
			t.Fatal("stream must continue")
		}
	}
	if err := w.Commit(); err != ErrFull {
		t.Fatalf("want ErrFull, got %v", err)
	}
	if s.Used() != 0 || s.Reserved() != 0 {
		t.Fatalf("used=%d reserved=%d", s.Used(), s.Reserved())
	}
}

// Concurrent writers each start under the limit; together they must not
// exceed it, and reservations are fully released afterwards.
func TestHardCapConcurrentWriters(t *testing.T) {
	s, clk := storeWithClock(t)
	e := NewEvictor(s, Policy{Limit: 1000, HardCap: true}, clk.Now)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(seed byte) {
			defer wg.Done()
			b := bytes.Repeat([]byte{seed}, 400)
			w := s.NewBlobWriter(digestOf(b), "r/x", e.Room)
			for j := 0; j < len(b); j += 50 {
				_, _ = w.Write(b[j : j+50])
				if u, r := s.Usage(); u+r > 1000 {
					t.Errorf("over limit mid-write: used=%d reserved=%d", u, r)
				}
			}
			_ = w.Commit()
		}(byte(i + 1))
	}
	wg.Wait()
	if s.Used() > 1000 || s.Reserved() != 0 {
		t.Fatalf("used=%d reserved=%d", s.Used(), s.Reserved())
	}
	// Writers that start together share the room chunk by chunk, so how
	// many complete varies (at most two 400 B blobs fit); the guarantee is
	// the cap, never how many get cached.
	if s.Used()%400 != 0 || s.Used() > 800 {
		t.Fatalf("partial or excess blobs stored: %d B", s.Used())
	}
}

func TestHardCapManifest(t *testing.T) {
	s, clk := storeWithClock(t)
	NewEvictor(s, Policy{Limit: 100, HardCap: true}, clk.Now)
	m := bytes.Repeat([]byte("x"), 200)
	if err := s.PutManifest(digestOf(m), "application/json", "r/x", m, nil); err != ErrFull {
		t.Fatalf("oversize manifest: %v", err)
	}
}
