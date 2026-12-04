package ipam

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// controllableStorage wraps the in-memory storage and allows tests to inject storage
// failures or to block individual operations mid-flight. It is used to exercise the
// namespace deletion state machine deterministically, including concurrent scenarios.
type controllableStorage struct {
	Storage

	lock sync.Mutex

	failDeleteAllPrefixes bool
	deleteAllPrefixesErr  error
	failDeleteNamespace   bool
	deleteNamespaceErr    error

	deleteAllPrefixesCalls int
	deleteNamespaceCalls   int

	// when non-nil, DeleteAllPrefixes invokes the hook while the namespace deletion is in
	// progress and holds the storage call until the hook returns.
	onDeleteAllPrefixes func()
	// when non-nil, UpdatePrefix invokes the hook while a mutating operation is in flight.
	onUpdatePrefix func()
}

func newControllableStorage(ctx context.Context) *controllableStorage {
	return &controllableStorage{Storage: NewMemory(ctx)}
}

func (s *controllableStorage) DeleteAllPrefixes(ctx context.Context, namespace string) error {
	if hook := s.onDeleteAllPrefixes; hook != nil {
		hook()
	}
	s.lock.Lock()
	s.deleteAllPrefixesCalls++
	fail := s.failDeleteAllPrefixes
	err := s.deleteAllPrefixesErr
	s.lock.Unlock()
	if fail {
		return err
	}
	return s.Storage.DeleteAllPrefixes(ctx, namespace)
}

func (s *controllableStorage) DeleteNamespace(ctx context.Context, namespace string) error {
	s.lock.Lock()
	s.deleteNamespaceCalls++
	fail := s.failDeleteNamespace
	err := s.deleteNamespaceErr
	s.lock.Unlock()
	if fail {
		return err
	}
	return s.Storage.DeleteNamespace(ctx, namespace)
}

func (s *controllableStorage) UpdatePrefix(ctx context.Context, prefix Prefix, namespace string) (Prefix, error) {
	if hook := s.onUpdatePrefix; hook != nil {
		hook()
	}
	return s.Storage.UpdatePrefix(ctx, prefix, namespace)
}

func newControllableIpamer(ctx context.Context) (*ipamer, *controllableStorage) {
	storage := newControllableStorage(ctx)
	return &ipamer{storage: storage, ns: newNamespaceCoordinator()}, storage
}

// TestNamespaceCoordinator_States verifies the raw state transitions of the coordinator, in
// particular that the "deleting" rejection is distinguishable from "does not exist".
func TestNamespaceCoordinator_States(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newNamespaceCoordinator()
	const ns = "tenant"

	// an available namespace accepts writes
	release, err := c.beginNamespaceWrite(ctx, ns)
	require.NoError(t, err)
	release()

	// entering the deleting state rejects writes with ErrNamespaceDeleting
	release, doDelete, conflict, err := c.beginNamespaceDeletion(ctx, ns)
	require.NoError(t, err)
	require.True(t, doDelete)
	require.False(t, conflict)

	// rejection is lock-free and must not block on the held write lock
	_, err = c.beginNamespaceWrite(ctx, ns)
	require.ErrorIs(t, err, ErrNamespaceDeleting)
	require.NotErrorIs(t, err, ErrNamespaceDoesNotExist)

	// rollback restores the available state; afterwards the write lock can be released
	c.rollbackNamespaceDeletion(ctx, ns)
	release()
	release, err = c.beginNamespaceWrite(ctx, ns)
	require.NoError(t, err)
	release()

	// a successful deletion marks the namespace as deleted
	release, doDelete, _, err = c.beginNamespaceDeletion(ctx, ns)
	require.NoError(t, err)
	require.True(t, doDelete)
	c.finishNamespaceDeletion(ctx, ns)
	release()

	_, err = c.beginNamespaceWrite(ctx, ns)
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)

	// repeated deletion of a deleted namespace is an idempotent no-op
	release, doDelete, conflict, err = c.beginNamespaceDeletion(ctx, ns)
	require.NoError(t, err)
	require.Nil(t, release)
	require.False(t, doDelete)
	require.False(t, conflict)

	// recreating the namespace resets it to the available empty state
	release, err = c.beginNamespaceCreation(ctx, ns)
	require.NoError(t, err)
	release()
	release, err = c.beginNamespaceWrite(ctx, ns)
	require.NoError(t, err)
	release()

	// creating a namespace while it is being deleted is rejected
	release, _, _, err = c.beginNamespaceDeletion(ctx, ns)
	require.NoError(t, err)
	_, err = c.beginNamespaceCreation(ctx, ns)
	require.ErrorIs(t, err, ErrNamespaceDeleting)
	c.rollbackNamespaceDeletion(ctx, ns)
	release()
}

// TestNamespaceDelete_Normal covers the normal deletion path: all prefixes and IPs become
// invisible, the deletion is idempotent and deleting an unknown namespace is not an error.
func TestNamespaceDelete_Normal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	i, storage := newControllableIpamer(ctx)
	const ns = "tenant-normal"
	nsCtx := NewContextWithNamespace(ctx, ns)

	require.NoError(t, i.CreateNamespace(ctx, ns))

	p, err := i.NewPrefix(nsCtx, "10.0.0.0/24")
	require.NoError(t, err)
	require.NotNil(t, p)

	// an IP on a dedicated prefix (a prefix with child prefixes can no longer hold IPs)
	ipPrefix, err := i.NewPrefix(nsCtx, "10.0.1.0/24")
	require.NoError(t, err)
	require.NotNil(t, ipPrefix)

	child, err := i.AcquireChildPrefix(nsCtx, "10.0.0.0/24", 26)
	require.NoError(t, err)
	require.NotNil(t, child)

	ip, err := i.AcquireIP(nsCtx, "10.0.1.0/24")
	require.NoError(t, err)
	require.NotNil(t, ip)

	// deleting a namespace with allocated prefixes, child prefixes and IPs removes everything
	require.NoError(t, i.DeleteNamespace(ctx, ns))
	require.Equal(t, 1, storage.deleteAllPrefixesCalls)
	require.Equal(t, 1, storage.deleteNamespaceCalls)

	// the namespace and all of its data are invisible afterwards
	_, err = i.PrefixFrom(nsCtx, "10.0.0.0/24")
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	_, err = i.PrefixFrom(nsCtx, "10.0.1.0/24")
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	_, err = i.ReadAllPrefixCidrs(nsCtx)
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	_, err = i.AcquireIP(nsCtx, "10.0.1.0/24")
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	_, err = i.NewPrefix(nsCtx, "10.0.2.0/24")
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)

	namespaces, err := i.ListNamespaces(ctx)
	require.NoError(t, err)
	require.NotContains(t, namespaces, ns)

	// repeated deletion must be idempotent and must not touch the storage again
	require.NoError(t, i.DeleteNamespace(ctx, ns))
	require.NoError(t, i.DeleteNamespace(ctx, ns))
	require.Equal(t, 1, storage.deleteAllPrefixesCalls, "idempotent repeat deletes must not re-enter storage")
	require.Equal(t, 1, storage.deleteNamespaceCalls)

	// deleting a namespace that never existed is also idempotent
	require.NoError(t, i.DeleteNamespace(ctx, "never-existed"))
}

// TestNamespaceDelete_StorageFailureRollback covers the rollback path: a storage error during
// deletion restores the available state, preserves existing data and reports a retryable,
// distinguishable error. A later retry succeeds.
func TestNamespaceDelete_StorageFailureRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	i, storage := newControllableIpamer(ctx)
	const ns = "tenant-rollback"
	nsCtx := NewContextWithNamespace(ctx, ns)

	require.NoError(t, i.CreateNamespace(ctx, ns))
	_, err := i.NewPrefix(nsCtx, "10.1.0.0/24")
	require.NoError(t, err)
	ip, err := i.AcquireIP(nsCtx, "10.1.0.0/24")
	require.NoError(t, err)
	require.NotNil(t, ip)

	storageErr := errors.New("simulated storage outage")

	// failure while deleting the prefixes must roll back to the available state
	storage.failDeleteAllPrefixes = true
	storage.deleteAllPrefixesErr = storageErr
	err = i.DeleteNamespace(ctx, ns)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNamespaceDeleteFailed)
	require.True(t, IsRetryable(err), "storage failure must be reported as retryable")
	require.ErrorIs(t, err, storageErr)

	// existing data must be untouched and the namespace must be usable again
	p, err := i.PrefixFrom(nsCtx, "10.1.0.0/24")
	require.NoError(t, err)
	require.NotNil(t, p)
	ips, err := i.ListIPs(nsCtx, "10.1.0.0/24")
	require.NoError(t, err)
	require.Len(t, ips, 1)
	require.Equal(t, ip.IP.String(), ips[0].IP.String())

	another, err := i.AcquireIP(nsCtx, "10.1.0.0/24")
	require.NoError(t, err, "namespace must be writable again after rollback")
	require.NotNil(t, another)

	// failure while deleting the namespace itself. The prefixes have already been removed at
	// this point, but the namespace must still be rolled back to the available state instead
	// of being left half-deleted.
	storage.failDeleteAllPrefixes = false
	storage.failDeleteNamespace = true
	storage.deleteNamespaceErr = storageErr
	err = i.DeleteNamespace(ctx, ns)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNamespaceDeleteFailed)
	require.True(t, IsRetryable(err))

	// after the rollback the namespace itself is still available and can be used again
	require.NoError(t, i.CreateNamespace(ctx, ns), "idempotent recreate must work on the rolled back namespace")
	p, err = i.NewPrefix(nsCtx, "10.1.1.0/24")
	require.NoError(t, err, "namespace must be writable again after the second rollback")
	require.NotNil(t, p)

	// retrying with a healthy storage succeeds
	storage.failDeleteNamespace = false
	require.NoError(t, i.DeleteNamespace(ctx, ns))
	_, err = i.ReadAllPrefixCidrs(nsCtx)
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
}

// TestNamespaceDelete_ConcurrentAllocationWins covers the concurrent path where the
// allocation commits while the deletion is waiting: the allocation succeeds and the
// namespace remains available, the deletion reports a retryable conflict.
func TestNamespaceDelete_ConcurrentAllocationWins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for range 25 {
		i, storage := newControllableIpamer(ctx)
		const ns = "tenant-concurrent-a"
		nsCtx := NewContextWithNamespace(ctx, ns)

		require.NoError(t, i.CreateNamespace(ctx, ns))
		_, err := i.NewPrefix(nsCtx, "10.2.0.0/24")
		require.NoError(t, err)

		allocationEntered := make(chan struct{})
		releaseAllocation := make(chan struct{})
		storage.onUpdatePrefix = func() {
			close(allocationEntered)
			<-releaseAllocation
		}

		allocationDone := make(chan error, 1)
		go func() {
			_, err := i.AcquireIP(nsCtx, "10.2.0.0/24")
			allocationDone <- err
		}()

		<-allocationEntered // the allocation now holds the namespace gate and is blocked in storage

		deleteStarted := make(chan struct{})
		deleteDone := make(chan error, 1)
		go func() {
			close(deleteStarted)
			deleteDone <- i.DeleteNamespace(ctx, ns)
		}()
		<-deleteStarted

		// let the blocked allocation finish; the deletion is still waiting for the gate
		close(releaseAllocation)

		allocErr := <-allocationDone
		require.NoError(t, allocErr, "the allocation that committed first must succeed")

		deleteErr := <-deleteDone
		require.Error(t, deleteErr)
		require.True(t, IsRetryable(deleteErr), "the conflicting deletion must be retryable: %v", deleteErr)

		// the namespace still exists with the freshly allocated IP
		cidrs, err := i.ReadAllPrefixCidrs(nsCtx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"10.2.0.0/24"}, cidrs)
		ips, err := i.ListIPs(nsCtx, "10.2.0.0/24")
		require.NoError(t, err)
		require.Len(t, ips, 1)

		// the storage deletion must never have run for the conflicting attempt
		require.Equal(t, 0, storage.deleteAllPrefixesCalls)

		// a subsequent deletion without concurrent writers succeeds
		require.NoError(t, i.DeleteNamespace(ctx, ns))
		_, err = i.ReadAllPrefixCidrs(nsCtx)
		require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	}
}

// TestNamespaceDelete_ConcurrentDeletionWins covers the concurrent path where the deletion
// starts first: the namespace enters the deleting state, the concurrent allocation is
// rejected and once the deletion completes all data is gone.
func TestNamespaceDelete_ConcurrentDeletionWins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for range 25 {
		i, storage := newControllableIpamer(ctx)
		const ns = "tenant-concurrent-d"
		nsCtx := NewContextWithNamespace(ctx, ns)

		require.NoError(t, i.CreateNamespace(ctx, ns))
		_, err := i.NewPrefix(nsCtx, "10.3.0.0/24")
		require.NoError(t, err)

		deletionEntered := make(chan struct{})
		releaseDeletion := make(chan struct{})
		storage.onDeleteAllPrefixes = func() {
			close(deletionEntered)
			<-releaseDeletion
		}

		deleteDone := make(chan error, 1)
		go func() {
			deleteDone <- i.DeleteNamespace(ctx, ns)
		}()

		<-deletionEntered // deletion holds the gate in the "deleting" state now

		// while deletion is in progress, every mutating operation must be rejected with the
		// distinguishable deleting error
		_, err = i.NewPrefix(NewContextWithNamespace(ctx, ns), "10.3.1.0/24")
		require.ErrorIs(t, err, ErrNamespaceDeleting)
		require.NotErrorIs(t, err, ErrNamespaceDoesNotExist)

		allocationDone := make(chan error, 1)
		go func() {
			_, err := i.AcquireIP(nsCtx, "10.3.0.0/24")
			allocationDone <- err
		}()

		// finish the deletion; the blocked allocation must then fail because the namespace
		// is gone, it must never succeed against a deleted namespace
		close(releaseDeletion)
		require.NoError(t, <-deleteDone)

		allocErr := <-allocationDone
		require.Error(t, allocErr)
		require.True(t,
			errors.Is(allocErr, ErrNamespaceDeleting) || errors.Is(allocErr, ErrNamespaceDoesNotExist),
			"allocation must be rejected, got: %v", allocErr)

		// no IP may have been persisted against the deleted namespace
		_, err = i.ReadAllPrefixCidrs(nsCtx)
		require.ErrorIs(t, err, ErrNamespaceDoesNotExist)
	}
}

// TestNamespaceDelete_Recreate covers the recreate path: a recreated namespace with the same
// name starts empty and never sees data from the previous generation.
func TestNamespaceDelete_Recreate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	i, _ := newControllableIpamer(ctx)
	const ns = "tenant-recreate"
	nsCtx := NewContextWithNamespace(ctx, ns)

	require.NoError(t, i.CreateNamespace(ctx, ns))

	// an IP-bearing prefix and a separate parent prefix with a child prefix
	_, err := i.NewPrefix(nsCtx, "10.4.0.0/24")
	require.NoError(t, err)
	_, err = i.AcquireSpecificIP(nsCtx, "10.4.0.0/24", "10.4.0.5")
	require.NoError(t, err)

	_, err = i.NewPrefix(nsCtx, "10.4.8.0/24")
	require.NoError(t, err)
	_, err = i.AcquireChildPrefix(nsCtx, "10.4.8.0/24", 26)
	require.NoError(t, err)

	require.NoError(t, i.DeleteNamespace(ctx, ns))

	// recreate the namespace under the same name: it must start from an empty state
	require.NoError(t, i.CreateNamespace(ctx, ns))

	cidrs, err := i.ReadAllPrefixCidrs(nsCtx)
	require.NoError(t, err)
	require.Empty(t, cidrs, "recreated namespace must not see prefixes from the previous generation")

	// the same CIDR can be created again, which would fail if old data was still around
	p, err := i.NewPrefix(nsCtx, "10.4.0.0/24")
	require.NoError(t, err)
	require.NotNil(t, p)

	ip, err := i.AcquireIP(nsCtx, "10.4.0.0/24")
	require.NoError(t, err)
	require.Equal(t, "10.4.0.1", ip.IP.String(), "allocation must start from scratch")

	// a deletion of the old generation must not have removed the recreated namespace:
	// deleting again is an explicit action on the current generation and works normally
	require.NoError(t, i.DeleteNamespace(ctx, ns))
	_, err = i.NewPrefix(nsCtx, "10.4.1.0/24")
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)

	// and recreating once more is again a clean slate
	require.NoError(t, i.CreateNamespace(ctx, ns))
	cidrs, err = i.ReadAllPrefixCidrs(nsCtx)
	require.NoError(t, err)
	require.Empty(t, cidrs)
}

// TestNamespaceDelete_DoesNotTouchOtherNamespaces ensures deletion is scoped to one namespace.
func TestNamespaceDelete_DoesNotTouchOtherNamespaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	i, _ := newControllableIpamer(ctx)

	require.NoError(t, i.CreateNamespace(ctx, "a"))
	require.NoError(t, i.CreateNamespace(ctx, "b"))

	_, err := i.NewPrefix(NewContextWithNamespace(ctx, "a"), "10.5.0.0/24")
	require.NoError(t, err)
	_, err = i.NewPrefix(NewContextWithNamespace(ctx, "b"), "10.6.0.0/24")
	require.NoError(t, err)

	require.NoError(t, i.DeleteNamespace(ctx, "a"))

	_, err = i.ReadAllPrefixCidrs(NewContextWithNamespace(ctx, "a"))
	require.ErrorIs(t, err, ErrNamespaceDoesNotExist)

	cidrs, err := i.ReadAllPrefixCidrs(NewContextWithNamespace(ctx, "b"))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"10.6.0.0/24"}, cidrs)
}
