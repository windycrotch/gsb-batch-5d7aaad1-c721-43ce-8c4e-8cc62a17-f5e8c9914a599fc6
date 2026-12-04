package scaler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// JobStore persists which job each runner is running, so runners adopted
// after a daemon restart keep their repo/workflow/job labels (rfc GHA-008).
// One small JSON file per scaler; nil disables persistence.
type JobStore struct {
	mu   sync.Mutex
	path string
	m    map[string]JobInfo // runner name -> job
}

// OpenJobStore loads (or creates) the store at dir/<owner-key>.json.
func OpenJobStore(dir, owner string) *JobStore {
	if dir == "" {
		return nil
	}
	_ = os.MkdirAll(dir, 0o700)
	safe := filepath.Base(filepath.Clean("/" + owner)) // owner is "<profile>/<scale set>"
	if p, s, ok := cutOwner(owner); ok {
		safe = p + "__" + s
	}
	js := &JobStore{path: filepath.Join(dir, "jobs-"+safe+".json"), m: map[string]JobInfo{}}
	if b, err := os.ReadFile(js.path); err == nil {
		_ = json.Unmarshal(b, &js.m)
	}
	return js
}

func cutOwner(o string) (string, string, bool) {
	for i := 0; i < len(o); i++ {
		if o[i] == '/' {
			return o[:i], o[i+1:], true
		}
	}
	return "", "", false
}

func (js *JobStore) get(runner string) (JobInfo, bool) {
	if js == nil {
		return JobInfo{}, false
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	j, ok := js.m[runner]
	return j, ok
}

func (js *JobStore) put(runner string, j JobInfo) {
	if js == nil {
		return
	}
	js.mu.Lock()
	js.m[runner] = j
	js.saveLocked()
	js.mu.Unlock()
}

func (js *JobStore) drop(runner string) {
	if js == nil {
		return
	}
	js.mu.Lock()
	if _, ok := js.m[runner]; ok {
		delete(js.m, runner)
		js.saveLocked()
	}
	js.mu.Unlock()
}

// prune keeps only the given runners (called after Adopt).
func (js *JobStore) prune(keep map[string]bool) {
	if js == nil {
		return
	}
	js.mu.Lock()
	changed := false
	for n := range js.m {
		if !keep[n] {
			delete(js.m, n)
			changed = true
		}
	}
	if changed {
		js.saveLocked()
	}
	js.mu.Unlock()
}

func (js *JobStore) saveLocked() {
	b, err := json.Marshal(js.m)
	if err != nil {
		return
	}
	tmp := js.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, js.path)
	}
}

// legacyBackend is the backend of job store entries written before rfc
// GHA-022 recorded one (only sysbox-runc existed).
const legacyBackend = "sysbox-runc"

// sameBackend: a stored job belongs to the adopted runner only if both ran
// on the same backend (runner names are unique per backend, not across).
func sameBackend(stored, runner string) bool {
	if stored == "" {
		stored = legacyBackend
	}
	return runner == "" || stored == runner
}

// storedJob: the persisted job of an adopted runner, if it ran on the same
// backend (rfc GHA-022).
func (s *Scaler) storedJob(c runtime.Container) JobInfo {
	if j, ok := s.o.Jobs.get(c.Name); ok && sameBackend(j.Backend, c.Backend) {
		return j
	}
	return JobInfo{}
}
