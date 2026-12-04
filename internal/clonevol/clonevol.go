// Package clonevol implements cloned volumes (rfc GHA-032): a pool of base
// slots on a copy-on-write filesystem, a writable clone per runner, and the
// promotion of a finished runner's clone to the next base.
//
// Layout under the pool directory (uri):
//
//	active/          read-only base runners clone (absent: empty base)
//	latest/          read-only staged base, swapped into active by Swap
//	previous/        read-only rollback slot (the active before the last swap)
//	clones/<runner>  writable clone of active, one per runner
//	stage/<runner>   working copy of a finished clone being prepared
//
// The backend (btrfs today) only provides the CoW primitives; the slot
// logic, the rules and the size gates are backend-neutral.
package clonevol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Backend is the copy-on-write provider (rfc GHA-032 "CloneBackend"):
// snapshot lifecycle plus size accounting, two roles.
type Backend interface {
	Snapshotter
	Accounting
}

// Snapshotter creates and removes subvolumes.
type Snapshotter interface {
	Name() string
	// Check verifies dir is on a filesystem this backend handles.
	Check(dir string) error
	// Snapshot creates dst as a snapshot of src (readOnly or writable).
	// src == "" creates an empty subvolume.
	Snapshot(src, dst string, readOnly bool) error
	// Delete removes a subvolume (read-only ones too; absent is no error).
	Delete(path string) error
}

// Renamer is an optional backend ability: moving a slot (active ->
// previous, latest -> active). Default: os.Rename (btrfs subvolumes move
// like directories; zfs datasets need zfs rename).
type Renamer interface {
	Rename(from, to string) error
}

// ReferencedLimit is an optional backend marker: Limit caps the clone's
// referenced bytes (base + growth, zfs refquota) instead of its own growth
// (btrfs qgroup on exclusive bytes).
type ReferencedLimit interface {
	CapsReferenced() bool
}

// Freezer is an optional backend ability: make dst an independent,
// read-only copy of src, with no dependency on it (zfs: send | receive;
// zfs clones depend on their origin, so a clone-based base would pin the
// runner's clone). Default: Snapshot(src, dst, true) (btrfs snapshots are
// independent already).
type Freezer interface {
	Freeze(src, dst string) error
}

// rename moves a slot through the backend when it can.
func (p *Pool) rename(from, to string) error {
	if r, ok := p.be.(Renamer); ok {
		return r.Rename(from, to)
	}
	return os.Rename(from, to)
}

// Accounting reads sizes and enforces the per-clone limit.
type Accounting interface {
	// Exclusive: bytes owned only by path (its growth past what it shares).
	Exclusive(path string) (int64, error)
	// Total: all bytes referenced by path.
	Total(path string) (int64, error)
	// Limit caps path's exclusive bytes (0 = remove the limit).
	Limit(path string, bytes int64) error
	// Free: bytes free on the filesystem holding dir.
	Free(dir string) (int64, error)
}

// Facts are the trusted job facts a refresh rule is evaluated on (set by
// the CI driver, never by the job). Ref facts are looked up only when a
// rule needs them (RefLookup).
type Facts struct {
	Repo, Workflow, Event, Result string
	RefLookup                     func(context.Context) (ref string, protected, fork bool, err error)
}

// Rule: a promotion rule (config.RefreshRule implements it).
type Rule interface {
	Matches(repo, workflow, event, result string) bool
	NeedsRef() bool
	MatchesRef(ref string, protected, fork bool) bool
}

// Options configures a Pool.
type Options struct {
	Dir       string
	MaxBase   int64 // a base never exceeds this (0 = unlimited)
	MaxRunner int64 // per-runner limit: base + growth (0 = unlimited)
	Interval  time.Duration
	Rules     []Rule
	Prepare   []Step // applied in order to the stage copy before promotion
	// Space: the volume's free-space layers and policy (nil: the pool's
	// own file system with the default policy). Below a reserve no clone
	// is made and nothing is promoted.
	Space        *Space
	Now          func() time.Time
	OnPromotion  func(result, reason string)
	OnCloneSetup func(seconds float64)
}

// Pool is one cloned volume on one host.
type Pool struct {
	o  Options
	be Backend

	mu        sync.Mutex
	lastSwap  time.Time
	activeAt  time.Time
	stagedAt  time.Time
	refreshes int
	// sizes of the read-only slots, measured once per generation (Total
	// walks the tree on btrfs): -1 = unknown.
	activeSize, latestSize, previousSize int64
}

// Slot paths.
func (p *Pool) path(parts ...string) string {
	return filepath.Join(append([]string{p.o.Dir}, parts...)...)
}

// Errors callers act on.
var (
	ErrLowSpace = errors.New("clone pool: free space below the reserve")
)

// Open checks the pool directory and creates its layout.
func Open(be Backend, o Options) (*Pool, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.OnPromotion == nil {
		o.OnPromotion = func(string, string) {}
	}
	if o.OnCloneSetup == nil {
		o.OnCloneSetup = func(float64) {}
	}
	if err := os.MkdirAll(o.Dir, 0o711); err != nil {
		return nil, err
	}
	if err := be.Check(o.Dir); err != nil {
		return nil, err
	}
	for _, d := range []string{"clones", "stage"} {
		if err := os.MkdirAll(filepath.Join(o.Dir, d), 0o711); err != nil {
			return nil, err
		}
	}
	if o.Space == nil {
		o.Space = NewSpace(SpacePolicy{}, PoolLayer(be, o.Dir))
	}
	p := &Pool{o: o, be: be, activeSize: -1, latestSize: -1, previousSize: -1}
	p.dropUnfinished()
	if st, err := os.Stat(p.path("active")); err == nil {
		p.activeAt = st.ModTime()
		p.activeSize = p.measure(p.path("active"))
	}
	if exists(p.path("latest")) {
		p.latestSize = p.measure(p.path("latest"))
	}
	return p, nil
}

// dropUnfinished deletes copies of promotions interrupted by a restart
// (stage/<r>, latest.new.<r>): never a base, never a runner's clone.
func (p *Pool) dropUnfinished() {
	half, _ := filepath.Glob(p.path("latest.new.*"))
	stages, _ := filepath.Glob(p.path("stage", "*"))
	for _, d := range append(half, stages...) {
		_ = p.be.Delete(d)
	}
}

// measure: a read-only slot's size (-1 = unknown).
func (p *Pool) measure(path string) int64 {
	v, err := p.be.Total(path)
	if err != nil {
		return -1
	}
	return v
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// lowSpace: a layer is below its reserve (checked now).
func (p *Pool) lowSpace() bool {
	p.o.Space.Check()
	short, _ := p.o.Space.Short()
	return short
}

// PoolLayer is the pool's own file system as a space layer.
func PoolLayer(be Backend, dir string) Layer {
	return Layer{Name: "pool", Stat: func() (int64, int64, error) {
		free, err := be.Free(dir)
		if err != nil {
			return 0, 0, err
		}
		if sz, ok := be.(Sizer); ok {
			size, err := sz.Size(dir)
			return size, free, err
		}
		size, _, err := StatFS(dir)
		return size, free, err
	}}
}

// Clone gives runner a writable clone of the active base (an empty one when
// there is no base yet) and returns its path. With MaxRunner set, the
// clone's growth is capped at MaxRunner - base size.
func (p *Pool) Clone(ctx context.Context, runner string) (string, error) {
	dst := p.path("clones", runner)
	if exists(dst) {
		return dst, nil // adopted runner, or a retried start
	}
	if p.lowSpace() {
		return "", ErrLowSpace
	}
	start := p.o.Now()
	src := ""
	if exists(p.path("active")) {
		src = p.path("active")
	}
	if err := p.be.Snapshot(src, dst, false); err != nil {
		return "", fmt.Errorf("clone %s: %w", runner, err)
	}
	if err := p.limit(src, dst); err != nil {
		_ = p.be.Delete(dst)
		return "", err
	}
	p.o.OnCloneSetup(p.o.Now().Sub(start).Seconds())
	return dst, nil
}

// limit sets dst's growth cap: MaxRunner minus the base's size.
func (p *Pool) limit(base, dst string) error {
	if p.o.MaxRunner <= 0 {
		return nil
	}
	room := p.o.MaxRunner
	if rl, ok := p.be.(ReferencedLimit); ok && rl.CapsReferenced() {
		return p.be.Limit(dst, room) // the backend caps base + growth itself
	}
	if base != "" {
		p.mu.Lock()
		sz := p.activeSize
		p.mu.Unlock()
		if sz < 0 {
			return errors.New("base size unknown")
		}
		room -= sz
	}
	if room < 1<<20 {
		room = 1 << 20 // the base alone exceeds the limit: leave a minimal margin
	}
	return p.be.Limit(dst, room)
}

// Release deletes runner's clone (after its container is confirmed gone).
func (p *Pool) Release(runner string) error {
	dst := p.path("clones", runner)
	if !exists(dst) {
		return nil
	}
	return p.be.Delete(dst)
}

// Eligible reports whether a finished job may refresh the base; reason
// explains a "no": rule (nothing matches), ref_lookup (a rule needs the
// run's ref and the lookup failed: never promote on unknown facts).
func (p *Pool) Eligible(ctx context.Context, f Facts) (bool, string) {
	var cand []Rule
	for _, r := range p.o.Rules {
		if !r.Matches(f.Repo, f.Workflow, f.Event, f.Result) {
			continue
		}
		if !r.NeedsRef() {
			return true, ""
		}
		cand = append(cand, r)
	}
	if len(cand) == 0 {
		return false, "rule"
	}
	if f.RefLookup == nil {
		return false, "ref_lookup"
	}
	ref, prot, fork, err := f.RefLookup(ctx)
	if err != nil {
		return false, "ref_lookup"
	}
	for _, r := range cand {
		if r.MatchesRef(ref, prot, fork) {
			return true, ""
		}
	}
	return false, "rule"
}

// Promote stages runner's finished clone as latest: snapshot it, apply the
// prepare steps, check the size, then freeze it read-only as latest. Call
// after the runner's container is confirmed gone (its data is quiescent)
// and before Release. The clone itself is left as it was.
func (p *Pool) Promote(ctx context.Context, runner string) (string, error) {
	src := p.path("clones", runner)
	if !exists(src) {
		return "failed", fmt.Errorf("promote %s: no clone", runner)
	}
	if p.lowSpace() {
		p.o.OnPromotion("skipped", "low_space")
		return "skipped", nil
	}
	work := p.path("stage", runner)
	_ = p.be.Delete(work)
	if err := p.be.Snapshot(src, work, false); err != nil {
		p.o.OnPromotion("failed", "")
		return "failed", err
	}
	defer func() { _ = p.be.Delete(work) }()
	for _, st := range p.o.Prepare {
		if err := st.Apply(work); err != nil {
			p.o.OnPromotion("failed", "")
			return "failed", fmt.Errorf("prepare: %w", err)
		}
	}
	sz, err := p.be.Total(work)
	if err != nil {
		p.o.OnPromotion("failed", "")
		return "failed", err
	}
	if p.o.MaxBase > 0 && sz > p.o.MaxBase {
		p.o.OnPromotion("skipped", "too_large")
		return "skipped", fmt.Errorf("prepared clone is %d bytes, above the base limit %d: not promoted", sz, p.o.MaxBase)
	}
	if _, copies := p.be.(Freezer); copies && !p.o.Space.Room(sz) {
		// a full copy of the base (zfs) must not push a layer below its reserve
		p.o.OnPromotion("skipped", "low_space")
		return "skipped", fmt.Errorf("a %d-byte copy of the new base would go below the free-space reserve: not promoted", sz)
	}
	// freeze outside the lock (a zfs copy takes seconds to minutes; new
	// runners must keep cloning meanwhile); per-runner name, so concurrent
	// promotions don't collide
	next := p.path("latest.new." + runner)
	_ = p.be.Delete(next)
	if err := p.freeze(work, next); err != nil {
		_ = p.be.Delete(next)
		p.o.OnPromotion("failed", "")
		return "failed", err
	}
	return p.stage(next, sz)
}

func (p *Pool) freeze(src, dst string) error {
	if f, ok := p.be.(Freezer); ok {
		return f.Freeze(src, dst)
	}
	return p.be.Snapshot(src, dst, true)
}

// stage makes the frozen copy next (size bytes) the new latest (replacing
// an older staged one).
func (p *Pool) stage(next string, size int64) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if exists(p.path("latest")) {
		if err := p.be.Delete(p.path("latest")); err != nil {
			_ = p.be.Delete(next)
			p.o.OnPromotion("failed", "")
			return "failed", err
		}
	}
	if err := p.rename(next, p.path("latest")); err != nil {
		p.o.OnPromotion("failed", "")
		return "failed", err
	}
	p.stagedAt, p.latestSize = p.o.Now(), size
	p.refreshes++
	p.o.OnPromotion("promoted", "")
	return "promoted", nil
}

// Swap makes latest the active base if one is staged and Interval has
// passed since the last swap. Running runners keep their clones; new ones
// clone the new active. The old active becomes previous (rollback).
func (p *Pool) Swap() (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !exists(p.path("latest")) {
		return false, nil
	}
	now := p.o.Now()
	if !p.lastSwap.IsZero() && now.Sub(p.lastSwap) < p.o.Interval {
		return false, nil
	}
	if exists(p.path("active")) {
		if exists(p.path("previous")) {
			if err := p.be.Delete(p.path("previous")); err != nil {
				return false, err
			}
		}
		if err := p.rename(p.path("active"), p.path("previous")); err != nil {
			return false, err
		}
	}
	if err := p.rename(p.path("latest"), p.path("active")); err != nil {
		return false, err
	}
	p.lastSwap, p.activeAt = now, now
	p.previousSize, p.activeSize, p.latestSize = p.activeSize, p.latestSize, -1
	return true, nil
}

// Rollback makes previous the active base again (the current active is
// discarded). Returns an error when there is no previous base.
func (p *Pool) Rollback() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !exists(p.path("previous")) {
		return errors.New("no previous base to roll back to")
	}
	if exists(p.path("active")) {
		if err := p.be.Delete(p.path("active")); err != nil {
			return err
		}
	}
	if err := p.rename(p.path("previous"), p.path("active")); err != nil {
		return err
	}
	p.activeAt, p.activeSize, p.previousSize = p.o.Now(), p.previousSize, -1
	if p.activeSize < 0 {
		p.activeSize = p.measure(p.path("active"))
	}
	return nil
}

// deletePaths removes everything under root whose relative path matches
// one of res (directories matched are removed whole).
func deletePaths(root string, res []*regexp.Regexp) error {
	if len(res) == 0 {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, re := range res {
			if re.MatchString(rel) {
				if err := os.RemoveAll(path); err != nil {
					return err
				}
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		return nil
	})
}

// Stats is a pool snapshot for metrics.
type Stats struct {
	ActiveBytes, LatestBytes int64
	ActiveAge                time.Duration // 0 = no active base
	FreeBytes                int64
	Clones                   map[string][2]int64 // runner -> {own, total}
}

// Stats is cheap: base sizes are the cached per-generation values; per
// clone only its own growth (exclusive bytes; total = base + own).
// Unknown values are -1 / left out, never reported as zero.
func (p *Pool) Stats() Stats {
	p.mu.Lock()
	s := Stats{ActiveBytes: p.activeSize, LatestBytes: p.latestSize, FreeBytes: -1}
	if !exists(p.path("active")) {
		s.ActiveBytes = -1
	} else if !p.activeAt.IsZero() {
		s.ActiveAge = p.o.Now().Sub(p.activeAt)
	}
	if !exists(p.path("latest")) {
		s.LatestBytes = -1
	}
	p.mu.Unlock()
	if v, err := p.be.Free(p.o.Dir); err == nil {
		s.FreeBytes = v
	}
	s.Clones = map[string][2]int64{}
	es, _ := os.ReadDir(p.path("clones"))
	for _, e := range es {
		own, err := p.be.Exclusive(p.path("clones", e.Name()))
		if err != nil {
			continue
		}
		tot := int64(-1)
		if s.ActiveBytes >= 0 {
			tot = s.ActiveBytes + own // clones made from an older base: approximate
		}
		s.Clones[e.Name()] = [2]int64{own, tot}
	}
	return s
}

// ClonePath is where runner's clone lives (it may not exist).
func (p *Pool) ClonePath(runner string) string { return p.path("clones", runner) }

// Runners lists the runners that have a clone.
func (p *Pool) Runners() ([]string, error) {
	es, err := os.ReadDir(p.path("clones"))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out, nil
}
