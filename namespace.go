package ipam

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// errConcurrentNamespaceMutation is returned (wrapped as retryable) when a namespace
// deletion cannot proceed because another mutating operation committed while the deletion
// was waiting to run. The namespace stays available and the caller may retry the deletion.
var errConcurrentNamespaceMutation = errors.New("concurrent mutation while deleting namespace")

// namespaceState models the lifecycle state of a single namespace as seen by the ipamer.
type namespaceState int32

const (
	// namespaceAvailable is the normal state: prefix and IP operations are allowed.
	namespaceAvailable namespaceState = iota
	// namespaceDeleting is the intermediate state entered as soon as a deletion starts:
	// all new mutating operations (new prefix, acquire IP, acquire child prefix, ...) are
	// rejected with ErrNamespaceDeleting until the deletion either finishes or is rolled back.
	namespaceDeleting
	// namespaceDeleted is the terminal state after a successful deletion. It is kept as a
	// tombstone so that repeated DeleteNamespace calls stay idempotent and so that operations
	// on the removed namespace keep reporting ErrNamespaceDoesNotExist.
	namespaceDeleted
)

// namespaceEntry holds the synchronization primitives and lifecycle state of one namespace.
//
// Two locks cooperate:
//   - mu is an RWMutex held for the whole duration of an operation. Ordinary mutations take
//     a read lock and may run concurrently; a deletion takes the write lock and therefore
//     waits for every in-flight mutation to finish.
//   - startMu is a short critical section that only pairs the registration of mutations with
//     the moment a deletion claims the namespace (deletePending). It removes the otherwise
//     unclosable race between "a mutation that started first" and "a deletion that starts
//     first", so that the two can never silently interleave into an invalid outcome.
type namespaceEntry struct {
	mu      sync.RWMutex
	startMu sync.Mutex
	// state is stored atomically so that operations can reject a deleting/deleted namespace
	// lock-free. Every transition is additionally performed while the appropriate lock is held.
	state atomic.Int32
	// deletePending is set by a deletion while holding startMu, before it blocks on mu. Once
	// true, every mutation that reaches the startMu gate is rejected, so no new mutation can
	// start while a deletion is in progress. It is cleared again on finish or rollback.
	deletePending bool
	// activeWrites counts mutations which have passed the startMu gate and have not released
	// their operation lock yet. A non-zero value observed by a deletion while claiming the
	// namespace means a mutation committed first and the deletion must abort with a conflict.
	activeWrites int
}

func newNamespaceEntry() *namespaceEntry {
	e := &namespaceEntry{}
	e.state.Store(int32(namespaceAvailable))
	return e
}

func (e *namespaceEntry) currentState() namespaceState {
	return namespaceState(e.state.Load())
}

// namespaceCoordinator keeps track of namespace lifecycle states and provides the
// synchronization primitives used to make namespace deletion atomic with respect to
// concurrent allocations. It is backend agnostic, the same guarantees apply to every
// Storage implementation.
type namespaceCoordinator struct {
	// registryMu protects the namespaces map itself.
	registryMu sync.Mutex
	namespaces map[string]*namespaceEntry
}

func newNamespaceCoordinator() *namespaceCoordinator {
	return &namespaceCoordinator{
		namespaces: make(map[string]*namespaceEntry),
	}
}

// entry returns the registry entry for the namespace, creating it in the available state
// if it does not exist yet.
func (c *namespaceCoordinator) entry(namespace string) *namespaceEntry {
	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	e, ok := c.namespaces[namespace]
	if !ok {
		e = newNamespaceEntry()
		c.namespaces[namespace] = e
	}
	return e
}

// beginNamespaceWrite is the gate executed at the start of every namespace scoped mutating
// operation.
//
//   - If the namespace is available, a release function is returned and the operation may
//     proceed. A concurrent deletion cannot finish while the operation holds the gate.
//   - If a deletion is pending or in progress, ErrNamespaceDeleting is returned immediately
//     (distinct from ErrNamespaceDoesNotExist).
//   - If the namespace has already been deleted (or never existed), ErrNamespaceDoesNotExist
//     is returned.
func (c *namespaceCoordinator) beginNamespaceWrite(_ context.Context, namespace string) (func(), error) {
	e := c.entry(namespace)
	// Lock-free fast path for the common steady state and for terminal/deleting namespaces.
	switch e.currentState() {
	case namespaceDeleting:
		return nil, ErrNamespaceDeleting
	case namespaceDeleted:
		return nil, ErrNamespaceDoesNotExist
	}

	// Register the mutation before acquiring the operation lock, atomically with the
	// deletion's pending flag, so a concurrent deletion can reliably tell whether this
	// mutation started before or after it claimed the namespace.
	e.startMu.Lock()
	if e.deletePending || e.currentState() != namespaceAvailable {
		e.startMu.Unlock()
		if e.currentState() == namespaceDeleted {
			return nil, ErrNamespaceDoesNotExist
		}
		return nil, ErrNamespaceDeleting
	}
	e.activeWrites++
	e.startMu.Unlock()

	e.mu.RLock()
	// The state cannot flip to deleting while the read lock is held (a deletion needs the
	// write lock), but re-check defensively and undo the registration on the unlikely path.
	if e.currentState() != namespaceAvailable {
		e.mu.RUnlock()
		e.startMu.Lock()
		e.activeWrites--
		e.startMu.Unlock()
		if e.currentState() == namespaceDeleted {
			return nil, ErrNamespaceDoesNotExist
		}
		return nil, ErrNamespaceDeleting
	}

	return func() {
		e.mu.RUnlock()
		e.startMu.Lock()
		e.activeWrites--
		e.startMu.Unlock()
	}, nil
}

// beginNamespaceCreation is used by CreateNamespace.
//
// CreateNamespace is idempotent: an existing available namespace is a no-op. Creating a
// namespace that was previously deleted recreates it from an empty state (the storage layer
// itself is also idempotent). An attempt to create a namespace while a deletion of it is
// pending or in progress is rejected so that a deletion can never remove a freshly recreated
// namespace sharing the same name.
func (c *namespaceCoordinator) beginNamespaceCreation(_ context.Context, namespace string) (func(), error) {
	e := c.entry(namespace)
	if e.currentState() == namespaceDeleting {
		return nil, ErrNamespaceDeleting
	}
	e.startMu.Lock()
	if e.deletePending {
		e.startMu.Unlock()
		return nil, ErrNamespaceDeleting
	}
	e.mu.Lock()
	switch e.currentState() {
	case namespaceAvailable:
		// idempotent create, storage call is still performed by the caller
		return e.unlockBoth, nil
	case namespaceDeleting:
		e.mu.Unlock()
		e.startMu.Unlock()
		return nil, ErrNamespaceDeleting
	default:
		e.state.Store(int32(namespaceAvailable))
		return e.unlockBoth, nil
	}
}

// unlockBoth releases the operation lock and the registration lock in the correct order.
func (e *namespaceEntry) unlockBoth() {
	e.mu.Unlock()
	e.startMu.Unlock()
}

// beginNamespaceDeletion is used by DeleteNamespace.
//
// The returned values are:
//   - release: unlock function, nil if there is nothing to do for the caller;
//   - doDelete: true only if the caller must perform the storage deletion;
//   - conflict: true if another mutation was already in flight when this deletion started.
//     The namespace is left available and the caller must return a retryable error instead
//     of deleting, so that a successful allocation can never be followed by a namespace
//     removal.
//
// A deleted (or never existing) namespace produces (nil, false, false): the deletion is
// treated as already done and the storage is not touched again. This keeps repeated deletion
// idempotent and prevents deleting a freshly recreated namespace that shares the same name.
func (c *namespaceCoordinator) beginNamespaceDeletion(_ context.Context, namespace string) (release func(), doDelete bool, conflict bool, err error) {
	e := c.entry(namespace)

	e.startMu.Lock()
	switch e.currentState() {
	case namespaceDeleted:
		e.startMu.Unlock()
		return nil, false, false, nil
	case namespaceDeleting, namespaceAvailable:
		if e.deletePending {
			e.startMu.Unlock()
			return nil, false, false, ErrNamespaceDeleting
		}
	}
	// Mutations counted here have registered before the deletion claimed the namespace.
	// New mutations are blocked from this point on by deletePending.
	if e.activeWrites != 0 {
		e.startMu.Unlock()
		// Do not set deletePending: the deletion is aborted, the namespace stays fully
		// available and the in-flight mutations commit normally.
		return nil, false, true, nil
	}
	e.deletePending = true
	e.startMu.Unlock()

	// Wait for every in-flight mutation to release its read lock. Because deletePending is
	// set, no new mutation can start in the meantime.
	e.mu.Lock()
	e.state.Store(int32(namespaceDeleting))
	return e.unlockDeletion, true, false, nil
}

// unlockDeletion releases the operation lock acquired by beginNamespaceDeletion while keeping
// the deletion claimed until finish or rollback clears the pending flag.
func (e *namespaceEntry) unlockDeletion() {
	e.mu.Unlock()
}

// rollbackNamespaceDeletion returns the namespace from deleting back to available and clears
// the pending flag. It must be called when the storage layer reports an error during deletion
// so that existing allocations remain usable and the caller can retry the deletion later.
func (c *namespaceCoordinator) rollbackNamespaceDeletion(_ context.Context, namespace string) {
	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	e, ok := c.namespaces[namespace]
	if !ok {
		return
	}
	e.startMu.Lock()
	if e.currentState() == namespaceDeleting {
		e.state.Store(int32(namespaceAvailable))
	}
	e.deletePending = false
	e.startMu.Unlock()
}

// finishNamespaceDeletion marks the namespace as deleted and clears the pending flag. It must
// be called after the storage deletion succeeded.
func (c *namespaceCoordinator) finishNamespaceDeletion(_ context.Context, namespace string) {
	c.registryMu.Lock()
	defer c.registryMu.Unlock()
	e, ok := c.namespaces[namespace]
	if !ok {
		return
	}
	e.startMu.Lock()
	if e.currentState() == namespaceDeleting {
		e.state.Store(int32(namespaceDeleted))
	}
	e.deletePending = false
	e.startMu.Unlock()
}
