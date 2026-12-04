package scaler

import "sync"

// Budget is a process-wide cap on runner containers shared by all profiles
// (the root maxRunners). A nil *Budget means "no global cap".
//
// Slots are keyed by runner (owner/name), so accounting is idempotent: taking
// a slot for a runner that already holds one, or releasing one twice, never
// changes the count. A runner holds exactly one slot from the moment the
// scaler decides to start (or adopts) it until its container is confirmed
// gone (rfc GHA-004, GHA-005).
type Budget struct {
	mu    sync.Mutex
	limit int
	held  map[string]struct{}
}

// NewBudget returns a Budget, or nil when limit <= 0 (unlimited).
func NewBudget(limit int) *Budget {
	if limit <= 0 {
		return nil
	}
	return &Budget{limit: limit, held: map[string]struct{}{}}
}

// TryAcquire takes a slot for key; false when the cap is reached. A key that
// already holds a slot keeps it and returns true.
func (b *Budget) TryAcquire(key string) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.held[key]; ok {
		return true
	}
	if len(b.held) >= b.limit {
		return false
	}
	b.held[key] = struct{}{}
	return true
}

// Force takes a slot for key even above the cap (adopted leftovers already
// exist). Idempotent per key.
func (b *Budget) Force(key string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.held[key] = struct{}{}
	b.mu.Unlock()
}

// Release returns key's slot. Releasing a key without a slot is a no-op.
func (b *Budget) Release(key string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	delete(b.held, key)
	b.mu.Unlock()
}

// Holds reports whether key currently holds a slot.
func (b *Budget) Holds(key string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.held[key]
	return ok
}

// SetLimit changes the cap (rfc GHA-029: root maxRunners reloaded). Slots
// already held above a lower cap are kept until released; new ones wait.
func (b *Budget) SetLimit(limit int) {
	if b == nil || limit <= 0 {
		return
	}
	b.mu.Lock()
	b.limit = limit
	b.mu.Unlock()
}

// Limit returns the cap (0 for a nil Budget: unlimited).
func (b *Budget) Limit() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limit
}

// Used returns the number of slots taken.
func (b *Budget) Used() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.held)
}
