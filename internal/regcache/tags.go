package regcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Tags is the persisted state needed to serve a cached image while its
// upstream registry is unreachable (rfc GHA-007):
//
//   - the last digest each <registry>/<repo>:<tag> resolved to, and when;
//   - which manifest digests were fetched upstream ANONYMOUSLY with success
//     ("public": anyone may read them, so any runner may get them stale);
//   - which digests each blob/child belongs to is not needed: a stale
//     manifest is served together with grants for its children, exactly like
//     a fresh one.
//
// Stored as one small JSON file next to the cache objects, written atomically.
type Tags struct {
	mu   sync.Mutex
	path string
	now  func() time.Time
	st   tagState
}

type tagState struct {
	Tags   map[string]tagEntry  `json:"tags"`   // "<reg>/<repo>:<tag>" -> entry
	Public map[string]time.Time `json:"public"` // manifest digest -> last anonymous success
}

type tagEntry struct {
	Digest  string    `json:"digest"`
	Checked time.Time `json:"checked"`
}

// OpenTags loads (or creates) the tag state in dir.
func OpenTags(dir string, now func() time.Time) (*Tags, error) {
	if now == nil {
		now = time.Now
	}
	t := &Tags{path: filepath.Join(dir, "tags.json"), now: now,
		st: tagState{Tags: map[string]tagEntry{}, Public: map[string]time.Time{}}}
	b, err := os.ReadFile(t.path)
	if err == nil {
		var st tagState
		if json.Unmarshal(b, &st) == nil {
			if st.Tags != nil {
				t.st.Tags = st.Tags
			}
			if st.Public != nil {
				t.st.Public = st.Public
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return t, nil
}

func tagKey(reg, repo, tag string) string { return reg + "/" + repo + ":" + tag }

// Resolved records a successful upstream check of a tag (or digest).
// anonymous marks the digest public.
func (t *Tags) Resolved(reg, repo, ref, digest string, anonymous bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.st.Tags[tagKey(reg, repo, ref)] = tagEntry{Digest: digest, Checked: now}
	if anonymous {
		t.st.Public[digest] = now
	}
	t.saveLocked()
}

// Lookup returns the last known digest for a tag and when it was checked.
func (t *Tags) Lookup(reg, repo, ref string) (string, time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.st.Tags[tagKey(reg, repo, ref)]
	return e.Digest, e.Checked, ok
}

// Public reports whether a digest was ever served upstream to an anonymous
// request, and when that was last confirmed.
func (t *Tags) Public(digest string) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.st.Public[digest]
	return at, ok
}

// Forget drops state for digests that are no longer cached (eviction).
func (t *Tags) Forget(digests map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for k, e := range t.st.Tags {
		if digests[e.Digest] {
			delete(t.st.Tags, k)
			changed = true
		}
	}
	for d := range t.st.Public {
		if digests[d] {
			delete(t.st.Public, d)
			changed = true
		}
	}
	if changed {
		t.saveLocked()
	}
}

func (t *Tags) saveLocked() {
	b, err := json.Marshal(t.st)
	if err != nil {
		return
	}
	tmp := t.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, t.path)
	}
}
