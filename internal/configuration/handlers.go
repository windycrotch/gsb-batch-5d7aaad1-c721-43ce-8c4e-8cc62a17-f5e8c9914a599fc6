package configuration

import (
	"fmt"
	"sync"
)

// handlers is the OnChange registry. notify runs matching handlers in
// registration order, once per change set, sequentially; a panicking
// handler is recovered and reported, the others still run.
type handlers struct {
	mu      sync.Mutex
	next    int
	entries []handler
	onPanic func(patterns []string, recovered any)
}

type handler struct {
	id       int
	patterns []string
	fn       func(Change)
}

func (h *handlers) add(patterns []string, fn func(Change)) func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	id := h.next
	h.entries = append(h.entries, handler{id: id, patterns: append([]string(nil), patterns...), fn: fn})
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for i, e := range h.entries {
			if e.id == id {
				h.entries = append(h.entries[:i:i], h.entries[i+1:]...)
				return
			}
		}
	}
}

// notify calls each handler with at least one changed key matching its
// patterns. Keys in each Change are the matching subset.
func (h *handlers) notify(old, cur *frozen) {
	keys := changedKeys(old.tree, cur.tree)
	if len(keys) == 0 {
		return
	}
	h.mu.Lock()
	list := append([]handler(nil), h.entries...)
	onPanic := h.onPanic
	h.mu.Unlock()
	for _, e := range list {
		var mine []string
		for _, k := range keys {
			if matchAny(e.patterns, k) {
				mine = append(mine, k)
			}
		}
		if len(mine) > 0 {
			call(e, Change{Keys: mine, Old: old, New: cur}, onPanic)
		}
	}
}

func call(e handler, c Change, onPanic func([]string, any)) {
	defer func() {
		if r := recover(); r != nil && onPanic != nil {
			onPanic(e.patterns, r)
		}
	}()
	e.fn(c)
}

// panicError formats a recovered handler panic.
func panicError(patterns []string, r any) error {
	return fmt.Errorf("configuration: OnChange handler %v panicked: %v", patterns, r)
}
