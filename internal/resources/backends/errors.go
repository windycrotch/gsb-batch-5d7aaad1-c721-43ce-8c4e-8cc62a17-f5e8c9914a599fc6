package backends

import "errors"

// ResourceNotFound is returned when a resource does not exist in the storage backend.
var ResourceNotFound = errors.New("resource not found")

// ResourceMissingFromBackend is returned when a resource has a database record
// but its file cannot be found in the storage backend. This inconsistent state
// is reported separately from ResourceNotFound so callers can return a distinct
// error status and trigger recovery.
var ResourceMissingFromBackend = errors.New("resource record exists but the file is missing from the storage backend")
