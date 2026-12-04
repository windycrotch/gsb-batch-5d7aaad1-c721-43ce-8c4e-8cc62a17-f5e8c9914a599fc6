package regcache

import (
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Strategy orders evictions when the cache is above highWater.
type Strategy string

const (
	EvictLRU    Strategy = "lru"    // least recently used image first
	EvictOldest Strategy = "oldest" // first stored image first
	EvictTTL    Strategy = "ttl"    // no size-based eviction at all: only TTLs
)

// Policy configures the cap and the sweeper (rfc GHA-006 §5, GHA-010).
type Policy struct {
	Limit     int64 // bytes; 0 = unlimited
	HardCap   bool  // refuse to store beyond Limit (Room); soft = sweeper only
	HighWater int   // percent of Limit that triggers a size sweep (default 90)
	LowWater  int   // percent to sweep down to (default 80)
	Strategy  Strategy
	MaxAge    time.Duration    // default TTL since last use (default 720h)
	Exclude   []*regexp.Regexp // registry/repo patterns never evicted (= pin rules)
	// Rules: per-image settings (rfc GHA-010). nil = defaults (MaxAge, Exclude).
	Rules *Rules
}

// Validate checks a policy and fills defaults.
func (p *Policy) Validate() error {
	if p.HighWater == 0 {
		p.HighWater = 90
	}
	if p.LowWater == 0 {
		p.LowWater = 80
	}
	if p.Strategy == "" {
		p.Strategy = EvictLRU
	}
	if p.MaxAge == 0 {
		p.MaxAge = 720 * time.Hour
	}
	switch p.Strategy {
	case EvictLRU, EvictOldest, EvictTTL:
	default:
		return fmt.Errorf("eviction strategy %q: want lru, oldest or ttl", p.Strategy)
	}
	if p.LowWater <= 0 || p.HighWater > 100 || p.LowWater >= p.HighWater {
		return fmt.Errorf("eviction water marks: need 0 < lowWater (%d) < highWater (%d) <= 100", p.LowWater, p.HighWater)
	}
	if p.Limit < 0 {
		return fmt.Errorf("storage limit must be >= 0")
	}
	return nil
}

// Evictor enforces a Policy on a Store.
type Evictor struct {
	s   *Store
	p   Policy
	now func() time.Time
	mu  sync.Mutex // one sweep at a time
}

// NewEvictor returns an evictor and installs the hard cap on the store
// (exact: committed + in-flight bytes, enforced per written chunk). p must be
// validated.
func NewEvictor(s *Store, p Policy, now func() time.Time) *Evictor {
	if now == nil {
		now = time.Now
	}
	if p.HardCap && p.Limit > 0 {
		s.SetLimit(p.Limit)
	}
	return &Evictor{s: s, p: p, now: now}
}

// Room implements Options.Room: quick pre-check before starting an object
// (the store's reservation is the exact enforcement).
func (e *Evictor) Room(n int64) bool {
	if !e.p.HardCap || e.p.Limit <= 0 {
		return true
	}
	u, r := e.s.Usage()
	return u+r+n <= e.p.Limit
}

// Eviction reasons (metrics label).
const (
	ReasonTTL    = "ttl"
	ReasonFull   = "full"
	ReasonOrphan = "orphan"
)

// SweepResult reports one sweep.
type SweepResult struct {
	Before, After int64
	Removed       int   // objects
	Freed         int64 // bytes
	Images        int   // whole images evicted
	Reason        string
	Digests       map[string]bool  // removed digests (to forget tag/public state)
	ByReason      map[string]int64 // bytes freed per reason
	CountByReason map[string]int   // objects removed per reason
}

// settingsFor is the effective rule of an object: the strongest among the
// images (repos) it belongs to; objects without known repos get defaults.
func (e *Evictor) settingsFor(repos []string) Settings {
	def := e.defaults()
	if len(repos) == 0 {
		return def
	}
	var best Settings
	for i, r := range repos {
		s := e.settingsOf(r)
		if i == 0 || stronger(s, best) {
			best = s
		}
	}
	return best
}

func (e *Evictor) defaults() Settings {
	if e.p.Rules != nil {
		d := e.p.Rules.Default
		if d.MaxAge == 0 {
			d.MaxAge = e.p.MaxAge
		}
		return d
	}
	return Settings{Rule: DefaultRule, MaxAge: e.p.MaxAge, Cache: true}
}

func (e *Evictor) settingsOf(repo string) Settings {
	for _, re := range e.p.Exclude {
		if re.MatchString(repo) {
			s := e.defaults()
			s.Rule, s.Pin, s.MaxAge = "exclude:"+re.String(), true, 0
			return s
		}
	}
	s := e.defaults()
	if e.p.Rules != nil {
		s = e.p.Rules.For(repo)
	}
	if s.MaxAge == 0 && !s.Pin {
		s.MaxAge = e.p.MaxAge
	}
	return s
}

// image is a cached manifest/index with everything it references.
type image struct {
	root     string
	objects  map[string]bool // root + transitive children present in the store
	lastUsed time.Time       // newest use of any of its objects
	stored   time.Time       // first store of its root
	size     int64           // bytes only this image holds (computed per sweep)
	set      Settings
}

// graph builds images from the store snapshot. Child manifests of an index
// belong to the index's image; an object may belong to several images.
func (e *Evictor) graph(cands []Candidate) (map[string]*image, map[string]Candidate, map[string][]string) {
	byDg := make(map[string]Candidate, len(cands))
	for _, c := range cands {
		byDg[c.Digest] = c
	}
	kids, isChild := e.references(cands, byDg)
	imgs := map[string]*image{}
	users := map[string][]string{} // object -> image roots using it
	for _, c := range cands {
		if !c.Manifest || isChild[c.Digest] {
			continue
		}
		im := &image{root: c.Digest, objects: map[string]bool{}, stored: c.Stored}
		im.walk(c.Digest, byDg, kids)
		im.set = e.settingsFor(byDg[c.Digest].Repos)
		imgs[c.Digest] = im
		for d := range im.objects {
			users[d] = append(users[d], c.Digest)
		}
	}
	return imgs, byDg, users
}

// references reads every cached manifest and returns, per manifest, the
// digests it references (kids) and the set of manifests that are referenced
// by another cached manifest (isChild: index children, not image roots).
func (e *Evictor) references(cands []Candidate, byDg map[string]Candidate) (kids map[string][]string, isChild map[string]bool) {
	kids = map[string][]string{} // manifest -> referenced digests (present)
	isChild = map[string]bool{}
	for _, c := range cands {
		if !c.Manifest {
			continue
		}
		body, _, ok := e.s.ManifestNoTouch(c.Digest)
		if !ok {
			continue
		}
		for _, d := range children(body) {
			kids[c.Digest] = append(kids[c.Digest], d)
			if bc, ok := byDg[d]; ok && bc.Manifest {
				isChild[d] = true
			}
		}
	}
	return kids, isChild
}

// walk adds d and everything it transitively references (if present in the
// store) to the image, tracking the newest use among them.
func (im *image) walk(d string, byDg map[string]Candidate, kids map[string][]string) {
	if im.objects[d] {
		return
	}
	oc, ok := byDg[d]
	if !ok {
		return
	}
	im.objects[d] = true
	if oc.LastUsed.After(im.lastUsed) {
		im.lastUsed = oc.LastUsed
	}
	for _, k := range kids[d] {
		im.walk(k, byDg, kids)
	}
}

// sweep is the state of one Evictor.Sweep run.
type sweep struct {
	e     *Evictor
	now   time.Time
	res   SweepResult
	imgs  map[string]*image    // image roots -> image
	byDg  map[string]Candidate // every stored object
	users map[string][]string  // object -> image roots using it
	gone  map[string]bool      // images being removed
}

// Sweep removes, in this order: images past their TTL (since last use),
// orphan objects (no cached image references them) past the default TTL,
// then, above highWater (lru/oldest), whole images until lowWater. Pinned
// images are never removed; an object shared with an image that stays is
// kept.
func (e *Evictor) Sweep() SweepResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	sw := &sweep{e: e, res: SweepResult{Before: e.s.Used(), ByReason: map[string]int64{}, CountByReason: map[string]int{}}}
	sw.now = e.now()
	sw.imgs, sw.byDg, sw.users = e.graph(e.s.Snapshot())
	sw.gone = map[string]bool{}

	sw.expire()  // 1. TTL per image
	sw.orphans() // 2. unreferenced objects past their own TTL
	sw.shrink()  // 3. size: above highWater, down to lowWater
	sw.summarize()
	sw.res.After = e.s.Used()
	_ = e.s.SaveMeta(sw.res.Removed > 0)
	return sw.res
}

// removeObject deletes one object and accounts it under reason.
func (sw *sweep) removeObject(d, reason string) {
	n := sw.e.s.Remove(d)
	if n <= 0 {
		return
	}
	res := &sw.res
	res.Removed++
	res.Freed += n
	res.ByReason[reason] += n
	res.CountByReason[reason]++
	if res.Digests == nil {
		res.Digests = map[string]bool{}
	}
	res.Digests[d] = true
}

// removeImage marks the image gone and deletes its objects that no
// remaining image still uses.
func (sw *sweep) removeImage(im *image, reason string) {
	sw.gone[im.root] = true
	sw.res.Images++
	for d := range im.objects {
		if sw.stillUsed(d) {
			continue
		}
		sw.removeObject(d, reason)
	}
}

// stillUsed reports whether an image that stays uses object d.
func (sw *sweep) stillUsed(d string) bool {
	for _, u := range sw.users[d] {
		if !sw.gone[u] {
			return true
		}
	}
	return false
}

// expire removes unpinned images unused for longer than their MaxAge,
// least recently used first.
func (sw *sweep) expire() {
	var expired []*image
	for _, im := range sw.imgs {
		if !im.set.Pin && im.set.MaxAge > 0 && sw.now.Sub(im.lastUsed) > im.set.MaxAge {
			expired = append(expired, im)
		}
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i].lastUsed.Before(expired[j].lastUsed) })
	for _, im := range expired {
		sw.removeImage(im, ReasonTTL)
	}
}

// orphans removes objects no image references, past their own TTL.
func (sw *sweep) orphans() {
	for d, c := range sw.byDg {
		if len(sw.users[d]) > 0 || c.Manifest && sw.imgs[d] != nil {
			continue
		}
		set := sw.e.settingsFor(c.Repos)
		if set.Pin || sw.now.Sub(c.LastUsed) <= set.MaxAge {
			continue
		}
		sw.removeObject(d, ReasonOrphan)
	}
}

// shrink, above highWater (lru/oldest strategies with a limit), removes
// whole images (and loose objects as single-object "images"), never pinned
// ones, in strategy order until usage is at or below lowWater.
func (sw *sweep) shrink() {
	p := sw.e.p
	if p.Strategy == EvictTTL || p.Limit <= 0 || sw.e.s.Used()*100 <= p.Limit*int64(p.HighWater) {
		return
	}
	target := p.Limit * int64(p.LowWater) / 100
	for _, im := range sw.sizeOrder() {
		if sw.e.s.Used() <= target {
			break
		}
		sw.removeImage(im, ReasonFull)
	}
}

// sizeOrder lists the size-eviction candidates sorted by the strategy:
// first stored first (oldest) or least recently used first (lru).
func (sw *sweep) sizeOrder() []*image {
	var order []*image
	for _, im := range sw.imgs {
		if !sw.gone[im.root] && !im.set.Pin {
			order = append(order, im)
		}
	}
	for d, c := range sw.byDg {
		if len(sw.users[d]) > 0 || sw.res.Digests[d] {
			continue
		}
		if set := sw.e.settingsFor(c.Repos); !set.Pin {
			order = append(order, &image{root: d, objects: map[string]bool{d: true}, lastUsed: c.LastUsed, stored: c.Stored, set: set})
		}
	}
	if sw.e.p.Strategy == EvictOldest {
		sort.Slice(order, func(i, j int) bool { return order[i].stored.Before(order[j].stored) })
	} else {
		sort.Slice(order, func(i, j int) bool { return order[i].lastUsed.Before(order[j].lastUsed) })
	}
	return order
}

// summarize sets the human-readable Reason of the sweep (strongest first).
func (sw *sweep) summarize() {
	res := &sw.res
	switch {
	case res.ByReason[ReasonFull] > 0:
		res.Reason = fmt.Sprintf("above high water (%d%%), %s", sw.e.p.HighWater, sw.e.p.Strategy)
	case res.ByReason[ReasonTTL] > 0:
		res.Reason = ReasonTTL
	case res.ByReason[ReasonOrphan] > 0:
		res.Reason = "unreferenced"
	}
}

// Usage per rule: bytes held by images of each rule (an object shared by
// several rules counts once, for its strongest rule), and pinned bytes.
func (e *Evictor) Usage() (byRule map[string]int64, pinned int64) {
	cands := e.s.Snapshot()
	byRule = map[string]int64{}
	for _, c := range cands {
		set := e.settingsFor(c.Repos)
		byRule[set.Rule] += c.Size
		if set.Pin {
			pinned += c.Size
		}
	}
	return byRule, pinned
}
