package ipam

import "errors"

var (
	// ErrNotFound is returned if prefix or cidr was not found
	ErrNotFound = errors.New("NotFound")
	// ErrNoIPAvailable is returned if no IP is available anymore
	ErrNoIPAvailable = errors.New("NoIPAvailableError")
	// ErrAlreadyAllocated is returned if the requested address is not available
	ErrAlreadyAllocated = errors.New("AlreadyAllocatedError")
	// ErrOptimisticLockError is returned if insert or update conflicts with the existing data
	ErrOptimisticLockError = errors.New("OptimisticLockError")
	// ErrNamespaceDoesNotExist is returned when an operation is performed in a namespace that does not exist.
	ErrNamespaceDoesNotExist = errors.New("NamespaceDoesNotExist")
	// ErrNamespaceDeleting is returned when a mutating operation is attempted on a namespace
	// which is currently being deleted. It is intentionally distinct from
	// ErrNamespaceDoesNotExist so callers can tell a still-in-progress deletion apart from
	// a namespace that never existed or has already been removed.
	ErrNamespaceDeleting = errors.New("NamespaceDeleting")
	// ErrNamespaceDeleteFailed is returned when the deletion of a namespace fails because of
	// an underlying storage error. It wraps the storage error and is marked retryable, the
	// namespace itself is rolled back to the available state and existing data is left untouched.
	ErrNamespaceDeleteFailed = errors.New("NamespaceDeleteFailed")
	// ErrNameTooLong is returned when a name exceeds the databases max identifier length
	ErrNameTooLong = errors.New("NameTooLong")
)

// RetryableError marks an error as retryable. Callers (for example the gRPC/Connect service
// layer) can use errors.As to decide whether retrying the same request makes sense.
type RetryableError struct {
	err error
}

func (e *RetryableError) Error() string {
	return e.err.Error()
}

func (e *RetryableError) Unwrap() error {
	return e.err
}

// NewRetryableError wraps the given error so that it can be detected as retryable via
// errors.As(err, *RetryableError).
func NewRetryableError(err error) *RetryableError {
	return &RetryableError{err: err}
}

// IsRetryable reports whether the given error chain contains a RetryableError.
func IsRetryable(err error) bool {
	var retryable *RetryableError
	return errors.As(err, &retryable)
}
