package regcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var reDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Store is a content-addressed object store on disk:
//
//	<dir>/blobs/sha256/<hex>
//	<dir>/manifests/sha256/<hex>       (+ <hex>.type with the media type)
//	<dir>/tmp/                          (in-flight writes)
//
// Objects are written to tmp, verified against their digest and renamed, so a
// partial or corrupt object is never visible. An in-memory index (size,
// stored, last used) is rebuilt from disk at start.
type Store struct {
	dir string
	now func() time.Time

	mu       sync.Mutex
	idx      map[string]*object // digest -> object (blobs and manifests)
	used     int64              // bytes committed
	reserved int64              // bytes written by in-flight writers, not yet committed
	inUse    map[string]int     // digest -> active readers (never evicted while > 0)
	// limit, if > 0, is a hard cap on used+reserved (rfc GHA-007): a write
	// that would cross it is not stored (the client stream is unaffected).
	limit int64
	// onFull, if set, is called (without the lock) when a write is refused by
	// the hard cap (rfc GHA-010: sweep right away instead of at the next tick).
	onFull func()

	// meta persistence (rfc GHA-010): repos and last use per object survive
	// restarts in <dir>/meta.json, saved at most every metaEvery.
	dirty     bool
	lastSave  time.Time
	metaEvery time.Duration
}

// OnFull registers a callback for writes refused by the hard cap.
func (s *Store) OnFull(f func()) {
	s.mu.Lock()
	s.onFull = f
	s.mu.Unlock()
}

func (s *Store) full() {
	s.mu.Lock()
	f := s.onFull
	s.mu.Unlock()
	if f != nil {
		f()
	}
}

type metaEntry struct {
	Repos    []string  `json:"repos,omitempty"`
	LastUsed time.Time `json:"lastUsed"`
}

func (s *Store) metaPath() string { return filepath.Join(s.dir, "meta.json") }

func (s *Store) loadMeta() {
	b, err := os.ReadFile(s.metaPath())
	if err != nil {
		return
	}
	var m map[string]metaEntry
	if json.Unmarshal(b, &m) != nil {
		return
	}
	for d, e := range m {
		o, ok := s.idx[d]
		if !ok {
			continue
		}
		for _, r := range e.Repos {
			o.repos[r] = struct{}{}
		}
		// recorded last use wins over the file mtime (which is only the store time)
		if !e.LastUsed.IsZero() {
			o.lastUsed = e.LastUsed
		}
	}
}

// SaveMeta writes repos + last use of every object (atomic). force=false
// saves only if something changed and metaEvery has passed.
func (s *Store) SaveMeta(force bool) error {
	s.mu.Lock()
	if !force && (!s.dirty || s.now().Sub(s.lastSave) < s.metaEvery) {
		s.mu.Unlock()
		return nil
	}
	m := make(map[string]metaEntry, len(s.idx))
	for d, o := range s.idx {
		e := metaEntry{LastUsed: o.lastUsed}
		for r := range o.repos {
			e.Repos = append(e.Repos, r)
		}
		sort.Strings(e.Repos)
		m[d] = e
	}
	s.dirty = false
	s.lastSave = s.now()
	s.mu.Unlock()
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.dir, "tmp"), s.metaPath(), b)
}

// SetLimit makes the store refuse to keep more than limit bytes
// (committed + in flight). 0 = unlimited.
func (s *Store) SetLimit(limit int64) {
	s.mu.Lock()
	s.limit = limit
	s.mu.Unlock()
}

// Usage returns committed and in-flight bytes in one consistent read.
func (s *Store) Usage() (used, reserved int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, s.reserved
}

// Reserved returns bytes held by in-flight writers.
func (s *Store) Reserved() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserved
}

// reserve atomically takes n bytes against the limit; false if it would cross it.
func (s *Store) reserve(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limit > 0 && s.used+s.reserved+n > s.limit {
		return false
	}
	s.reserved += n
	return true
}

func (s *Store) unreserve(n int64) {
	s.mu.Lock()
	s.reserved -= n
	if s.reserved < 0 {
		s.reserved = 0
	}
	s.mu.Unlock()
}

type object struct {
	digest   string
	manifest bool
	size     int64
	stored   time.Time
	lastUsed time.Time
	repos    map[string]struct{} // registry/repo seen with it (for exclude rules)
}

// OpenStore opens (creating) a store and rebuilds its index from disk.
func OpenStore(dir string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{dir: dir, now: now, idx: map[string]*object{}, inUse: map[string]int{}, metaEvery: time.Minute}
	for _, d := range []string{"blobs/sha256", "manifests/sha256", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			return nil, err
		}
	}
	// leftovers from a crash mid-write
	tmps, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	for _, t := range tmps {
		_ = os.Remove(filepath.Join(dir, "tmp", t.Name()))
	}
	for _, kind := range []string{"blobs", "manifests"} {
		root := filepath.Join(dir, kind, "sha256")
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, ".type") {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			dg := "sha256:" + d.Name()
			if !reDigest.MatchString(dg) {
				return nil
			}
			s.idx[dg] = &object{digest: dg, manifest: kind == "manifests", size: info.Size(),
				stored: info.ModTime(), lastUsed: info.ModTime(), repos: map[string]struct{}{}}
			s.used += info.Size()
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	s.loadMeta()
	return s, nil
}

func (s *Store) path(manifest bool, digest string) string {
	kind := "blobs"
	if manifest {
		kind = "manifests"
	}
	return filepath.Join(s.dir, kind, "sha256", strings.TrimPrefix(digest, "sha256:"))
}

// Used returns the bytes stored.
func (s *Store) Used() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Count returns the number of stored objects.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.idx)
}

// touch marks an object used and associates it with a repository.
func (s *Store) touch(digest, repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, ok := s.idx[digest]; ok {
		o.lastUsed = s.now()
		if repo != "" {
			o.repos[repo] = struct{}{}
		}
		s.dirty = true
	}
}

// OpenBlob opens a cached blob for reading; release must be called when done
// (an open blob is never evicted). ok=false if not cached.
func (s *Store) OpenBlob(digest, repo string) (f *os.File, size int64, release func(), ok bool) {
	if !reDigest.MatchString(digest) {
		return nil, 0, nil, false
	}
	s.mu.Lock()
	o, known := s.idx[digest]
	if !known || o.manifest {
		s.mu.Unlock()
		return nil, 0, nil, false
	}
	s.inUse[digest]++
	s.mu.Unlock()
	rel := func() {
		s.mu.Lock()
		if s.inUse[digest]--; s.inUse[digest] <= 0 {
			delete(s.inUse, digest)
		}
		s.mu.Unlock()
	}
	f, err := os.Open(s.path(false, digest))
	if err != nil {
		rel()
		return nil, 0, nil, false
	}
	s.touch(digest, repo)
	return f, o.size, rel, true
}

// Manifest returns a cached manifest body and media type, verified.
func (s *Store) Manifest(digest, repo string) ([]byte, string, bool) {
	if !reDigest.MatchString(digest) {
		return nil, "", false
	}
	p := s.path(true, digest)
	body, err1 := os.ReadFile(p)
	mt, err2 := os.ReadFile(p + ".type")
	if err1 != nil || err2 != nil || digestOf(body) != digest {
		return nil, "", false
	}
	s.touch(digest, repo)
	return body, strings.TrimSpace(string(mt)), true
}

// ManifestNoTouch reads a cached manifest without marking it used (the
// sweeper builds the image graph with it; touching would reset TTLs).
func (s *Store) ManifestNoTouch(digest string) ([]byte, string, bool) {
	if !reDigest.MatchString(digest) {
		return nil, "", false
	}
	p := s.path(true, digest)
	body, err1 := os.ReadFile(p)
	mt, err2 := os.ReadFile(p + ".type")
	if err1 != nil || err2 != nil || digestOf(body) != digest {
		return nil, "", false
	}
	return body, strings.TrimSpace(string(mt)), true
}

// PutManifest stores a manifest after verifying its digest.
func (s *Store) PutManifest(digest, mediaType, repo string, body []byte, room func(int64) bool) error {
	if digestOf(body) != digest {
		return errors.New("manifest digest mismatch")
	}
	if room != nil && !room(int64(len(body))) {
		s.full()
		return ErrFull
	}
	if !s.reserve(int64(len(body))) {
		s.full()
		return ErrFull
	}
	defer s.unreserve(int64(len(body)))
	p := s.path(true, digest)
	if err := writeAtomic(filepath.Join(s.dir, "tmp"), p+".type", []byte(mediaType)); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(s.dir, "tmp"), p, body); err != nil {
		return err
	}
	s.add(digest, true, int64(len(body)), repo)
	return nil
}

// ErrFull means the store has no room for an object (hard cap reached).
var ErrFull = errors.New("cache full")

// BlobWriter writes a blob while it is streamed to a client. Commit verifies
// the digest and makes it visible; Abort discards it. If the store refuses the
// object (no room), writes become no-ops and Commit returns ErrFull, but the
// caller's stream is unaffected.
type BlobWriter struct {
	s        *Store
	digest   string
	repo     string
	f        *os.File
	h        hash.Hash
	n        int64
	reserved int64 // bytes of this object held against the store limit
	dead     bool
	room     func(int64) bool
}

// NewBlobWriter starts writing digest. room(n) is asked before each chunk
// grows the object (cap enforcement); nil = unlimited.
func (s *Store) NewBlobWriter(digest, repo string, room func(int64) bool) *BlobWriter {
	w := &BlobWriter{s: s, digest: digest, repo: repo, h: sha256.New(), room: room}
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "blob-")
	if err != nil {
		w.dead = true
		return w
	}
	w.f = f
	return w
}

func (w *BlobWriter) Write(p []byte) (int, error) {
	w.h.Write(p)
	w.n += int64(len(p))
	if w.dead {
		return len(p), nil
	}
	if w.room != nil && !w.room(int64(len(p))) {
		w.abortFile()
		w.s.full()
		return len(p), nil
	}
	// Reserve this chunk against the hard cap before it hits the disk, so
	// neither one large blob nor concurrent writers can overshoot.
	if !w.s.reserve(int64(len(p))) {
		w.abortFile()
		w.s.full()
		return len(p), nil
	}
	w.reserved += int64(len(p))
	if _, err := w.f.Write(p); err != nil {
		w.abortFile()
	}
	return len(p), nil
}

func (w *BlobWriter) abortFile() {
	w.dead = true
	w.release()
	if w.f != nil {
		name := w.f.Name()
		w.f.Close()
		_ = os.Remove(name)
		w.f = nil
	}
}

// Commit verifies and publishes the blob. A digest mismatch is an error and
// nothing is stored.
func (w *BlobWriter) Commit() error {
	got := "sha256:" + hex.EncodeToString(w.h.Sum(nil))
	if got != w.digest {
		w.abortFile()
		return fmt.Errorf("blob digest mismatch: got %s", got[:19])
	}
	if w.dead {
		return ErrFull
	}
	name := w.f.Name()
	if err := w.f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, w.s.path(false, w.digest)); err != nil {
		_ = os.Remove(name)
		w.release()
		return err
	}
	// reservation becomes committed usage in one step (no window over the cap)
	w.s.commitReserved(w.digest, w.n, w.reserved, w.repo)
	w.reserved = 0
	return nil
}

// release returns this writer's reservation (idempotent).
func (w *BlobWriter) release() {
	if w.reserved > 0 {
		w.s.unreserve(w.reserved)
		w.reserved = 0
	}
}

// Abort discards a partial blob.
func (w *BlobWriter) Abort() { w.abortFile() }

// commitReserved turns res reserved bytes into a committed object of size.
// Both happen under one lock, so no other writer can take the room in between.
func (s *Store) commitReserved(digest string, size, res int64, repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved -= res
	if s.reserved < 0 {
		s.reserved = 0
	}
	s.addLocked(digest, false, size, repo)
}

func (s *Store) add(digest string, manifest bool, size int64, repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addLocked(digest, manifest, size, repo)
}

func (s *Store) addLocked(digest string, manifest bool, size int64, repo string) {
	now := s.now()
	s.dirty = true
	if o, ok := s.idx[digest]; ok {
		o.lastUsed = now
		if repo != "" {
			o.repos[repo] = struct{}{}
		}
		return
	}
	o := &object{digest: digest, manifest: manifest, size: size, stored: now, lastUsed: now, repos: map[string]struct{}{}}
	if repo != "" {
		o.repos[repo] = struct{}{}
	}
	s.idx[digest] = o
	s.used += size
}

// Remove deletes an object unless it is being read. Returns bytes freed.
func (s *Store) Remove(digest string) int64 {
	s.mu.Lock()
	o, ok := s.idx[digest]
	if !ok || s.inUse[digest] > 0 {
		s.mu.Unlock()
		return 0
	}
	delete(s.idx, digest)
	s.used -= o.size
	s.dirty = true
	s.mu.Unlock()
	p := s.path(o.manifest, digest)
	_ = os.Remove(p)
	if o.manifest {
		_ = os.Remove(p + ".type")
	}
	return o.size
}

// Candidate is an eviction candidate snapshot.
type Candidate struct {
	Digest   string
	Manifest bool
	Size     int64
	Stored   time.Time
	LastUsed time.Time
	Repos    []string
}

// Snapshot returns all objects not currently being read.
func (s *Store) Snapshot() []Candidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Candidate, 0, len(s.idx))
	for _, o := range s.idx {
		if s.inUse[o.digest] > 0 {
			continue
		}
		c := Candidate{Digest: o.digest, Manifest: o.manifest, Size: o.size, Stored: o.stored, LastUsed: o.lastUsed}
		for r := range o.repos {
			c.Repos = append(c.Repos, r)
		}
		sort.Strings(c.Repos)
		out = append(out, c)
	}
	return out
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeAtomic(tmpDir, dst string, b []byte) error {
	f, err := os.CreateTemp(tmpDir, "obj-")
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		_ = os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

var _ io.Writer = (*BlobWriter)(nil)
