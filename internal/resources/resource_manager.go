package resources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/HugeSpaceship/HugeSpaceship/internal/config"
	"github.com/HugeSpaceship/HugeSpaceship/internal/db/sqlc"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/local"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/pg_lob"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/s3"
	"github.com/HugeSpaceship/HugeSpaceship/internal/utils"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	PGLob string = "pg_lob"
	S3    string = "s3"
	Local string = "local"
)

// DefaultMaxResourceSize is the largest resource a client may upload unless a
// different limit is configured. LBP resource files are comfortably below this.
const DefaultMaxResourceSize int64 = 256 * 1024 * 1024

var (
	// ErrResourceTooLarge is returned before any data is written when the
	// advertised resource size exceeds the configured maximum.
	ErrResourceTooLarge = errors.New("resource exceeds the maximum allowed size")
	// ErrInvalidResource is returned before any data is written when the
	// uploaded content cannot be interpreted as a known resource type.
	ErrInvalidResource = errors.New("uploaded content is not a valid resource")
	// ErrDuplicateResource is returned by stores when a resource record is
	// inserted concurrently. It is used by the in-memory test store and is
	// also matched against PostgreSQL unique-violation errors.
	ErrDuplicateResource = errors.New("resource already exists")
)

// ResourceStore is the subset of sqlc.Queries the ResourceManager depends on.
// *sqlc.Queries satisfies it directly, and tests may substitute an in-memory
// implementation.
type ResourceStore interface {
	CheckResource(ctx context.Context, hash string) (bool, error)
	GetResource(ctx context.Context, hash string) (sqlc.Resource, error)
	InsertResource(ctx context.Context, arg sqlc.InsertResourceParams) error
	DeleteResource(ctx context.Context, hash string) error
}

// ResourceManager coordinates the storage backend and the resource records so
// that the two never diverge: every successful upload leaves both a readable
// backend object and a record, every failed upload leaves neither, and reads
// repair the two recoverable inconsistent states.
type ResourceManager struct {
	store   ResourceStore
	backend backends.ResourceBackend

	maxResourceSize int64

	// uploadFlights serializes concurrent uploads of the same hash within
	// this process. Different hashes proceed in parallel.
	flightLockMu sync.Mutex
	uploadLocks  map[string]*uploadFlight
}

// uploadFlight is a per-hash lock with a channel closed when the in-flight
// upload settles, so concurrent uploads of the same hash wait and then observe
// the settled state instead of racing it.
type uploadFlight struct {
	done chan struct{}
}

// NewResourceManager builds a ResourceManager backed by the configured
// storage backend.
func NewResourceManager(pool *pgxpool.Pool, cfg *config.Config) (*ResourceManager, error) {
	var backend backends.ResourceBackend

	switch cfg.ResourceServer.Backend {
	case PGLob:
		lobBackend, err := pg_lob.NewBackend(pool)
		if err != nil {
			return nil, err
		}
		backend = lobBackend
	case S3:
		s3Backend, err := s3.NewBackend(cfg)
		if err != nil {
			return nil, err
		}
		backend = s3Backend
	case Local:
		localBackend, err := local.NewBackend(cfg.ResourceServer.ResourcePath)
		if err != nil {
			return nil, err
		}
		backend = localBackend
	default:
		return nil, fmt.Errorf("unknown backend %s", cfg.ResourceServer.Backend)
	}

	return NewResourceManagerWithBackend(backend, sqlc.New(pool), DefaultMaxResourceSize), nil
}

// NewResourceManagerWithBackend wires a ResourceManager to an arbitrary
// backend and record store. It is the entry point used by tests.
func NewResourceManagerWithBackend(backend backends.ResourceBackend, store ResourceStore, maxResourceSize int64) *ResourceManager {
	if maxResourceSize <= 0 {
		maxResourceSize = DefaultMaxResourceSize
	}
	return &ResourceManager{
		store:           store,
		backend:         backend,
		maxResourceSize: maxResourceSize,
		uploadLocks:     make(map[string]*uploadFlight),
	}
}

// acquireUploadFlight serializes uploads of the same hash. The returned
// function releases the flight and must be called when the upload settles.
// If an upload for the hash is already in flight, the caller waits for it to
// finish and then becomes the next owner, observing the settled state.
func (rm *ResourceManager) acquireUploadFlight(hash string) func() {
	rm.flightLockMu.Lock()
	flight, ok := rm.uploadLocks[hash]
	if !ok {
		flight = &uploadFlight{done: make(chan struct{})}
		rm.uploadLocks[hash] = flight
		rm.flightLockMu.Unlock()
	} else {
		rm.flightLockMu.Unlock()
		<-flight.done // wait for the in-flight upload to settle
		return rm.acquireUploadFlight(hash)
	}

	return func() {
		rm.flightLockMu.Lock()
		if current, ok := rm.uploadLocks[hash]; ok && current == flight {
			delete(rm.uploadLocks, hash)
		}
		rm.flightLockMu.Unlock()
		close(flight.done)
	}
}

// UploadResult reports how an upload settled.
type UploadResult struct {
	// Created is true when this call wrote the object and record, false when
	// the resource already existed (or was reconciled) and nothing was written.
	Created bool
}

// UploadResource makes the pair (backend object, resource record) converge for
// the given hash. It is idempotent:
//   - record + object already present: no-op success
//   - object present, record missing: the record is rebuilt from the object
//   - record present, object missing: the object is rewritten from r
//   - neither present: object and record are created, and the upload is rolled
//     back if either step fails
//
// Concurrent calls for the same hash are serialized so that exactly one
// resource record is ever created. Validation failures happen before any write.
func (rm *ResourceManager) UploadResource(ctx context.Context, hash string, r io.Reader, size int64, userID uuid.UUID) (UploadResult, error) {
	if size < 0 {
		return UploadResult{}, fmt.Errorf("%w: unknown content length", ErrInvalidResource)
	}
	if size > rm.maxResourceSize {
		return UploadResult{}, fmt.Errorf("%w: %d bytes > %d byte limit", ErrResourceTooLarge, size, rm.maxResourceSize)
	}
	if r == nil {
		return UploadResult{}, fmt.Errorf("%w: empty request body", ErrInvalidResource)
	}

	release := rm.acquireUploadFlight(hash)
	defer release()

	recordExists, err := rm.store.CheckResource(ctx, hash)
	if err != nil {
		return UploadResult{}, err
	}
	objectExists, err := rm.backend.HasResource(ctx, hash)
	if err != nil {
		return UploadResult{}, err
	}

	switch {
	case recordExists && objectExists:
		// Already fully present: never write a second time.
		return UploadResult{Created: false}, nil

	case objectExists && !recordExists:
		// Orphaned backend object: rebuild the missing record instead of
		// erroring or overwriting the object.
		if err := rm.reconcileRecord(ctx, hash, userID); err != nil {
			return UploadResult{}, err
		}
		return UploadResult{Created: false}, nil

	case recordExists && !objectExists:
		// Record points at a lost object. Rewrite the object from this body.
		if err := rm.writeObjectFromReader(ctx, hash, r, size); err != nil {
			return UploadResult{}, err
		}
		return UploadResult{Created: false}, nil

	default:
		return rm.createResource(ctx, hash, r, size, userID)
	}
}

// createResource performs the full write path: validate type, write the backend
// object, insert the record, and verify convergence. Any failure after the
// object write rolls the object back so a failed upload leaves nothing behind.
func (rm *ResourceManager) createResource(ctx context.Context, hash string, r io.Reader, size int64, userID uuid.UUID) (UploadResult, error) {
	typedReader, resourceType, err := utils.GetResourceType(r)
	if err != nil {
		return UploadResult{}, fmt.Errorf("%w: %w", ErrInvalidResource, err)
	}
	if resourceType == utils.Unknown {
		return UploadResult{}, fmt.Errorf("%w: unrecognized resource type", ErrInvalidResource)
	}

	if err := rm.backend.UploadResource(ctx, hash, typedReader, size); err != nil {
		return UploadResult{}, err
	}

	insertErr := rm.store.InsertResource(ctx, sqlc.InsertResourceParams{
		Uploader: uploaderUUID(userID),
		Size:     size,
		Type:     sqlc.ResourceType(resourceType),
		Hash:     hash,
	})
	if insertErr != nil {
		if isDuplicateKeyError(insertErr) {
			// A concurrent writer won the record insert. Treat as success only
			// if the object is readable; otherwise surface a retriable error.
			verifyReader, getErr := rm.backend.GetResource(ctx, hash)
			if getErr == nil {
				_ = verifyReader.Close()
				return UploadResult{Created: false}, nil
			}
			return UploadResult{}, insertErr
		}

		// Record insert failed after the object was written: remove the object
		// so we never keep a file without a record.
		if delErr := rm.backend.DeleteResource(ctx, hash); delErr != nil {
			return UploadResult{}, fmt.Errorf("failed to insert resource record (%w) and cleanup of backend object also failed: %v", insertErr, delErr)
		}
		return UploadResult{}, insertErr
	}

	// Verify the converged state is actually readable. A failure here means the
	// backend lost the object between write and verify: remove the record and
	// the object so a failed upload leaves nothing behind and the next upload
	// can retry from a clean slate.
	verifyReader, err := rm.backend.GetResource(ctx, hash)
	if err != nil {
		if delErr := rm.store.DeleteResource(ctx, hash); delErr != nil {
			slog.Error("failed to remove record for unreadable resource", slog.String("hash", hash), slog.Any("error", delErr))
		}
		if delErr := rm.backend.DeleteResource(ctx, hash); delErr != nil {
			slog.Error("failed to remove unreadable backend object", slog.String("hash", hash), slog.Any("error", delErr))
		}
		return UploadResult{}, err
	}
	_ = verifyReader.Close()

	return UploadResult{Created: true}, nil
}

// writeObjectFromReader validates and writes a replacement backend object for a
// hash whose record already exists, then verifies the object is readable.
func (rm *ResourceManager) writeObjectFromReader(ctx context.Context, hash string, r io.Reader, size int64) error {
	typedReader, resourceType, err := utils.GetResourceType(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidResource, err)
	}
	if resourceType == utils.Unknown {
		return fmt.Errorf("%w: unrecognized resource type", ErrInvalidResource)
	}

	if err := rm.backend.UploadResource(ctx, hash, typedReader, size); err != nil {
		return err
	}
	verifyReader, err := rm.backend.GetResource(ctx, hash)
	if err != nil {
		return err
	}
	_ = verifyReader.Close()
	return nil
}

// reconcileRecord rebuilds a missing resource record from an object that is
// already present in the backend.
func (rm *ResourceManager) reconcileRecord(ctx context.Context, hash string, userID uuid.UUID) error {
	reader, err := rm.backend.GetResource(ctx, hash)
	if err != nil {
		return err
	}
	defer reader.Close()

	typedReader, resourceType, err := utils.GetResourceType(reader)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidResource, err)
	}

	// Drain the object through a counter to record its real size.
	counter := &countingReader{r: typedReader}
	if _, err := io.Copy(io.Discard, counter); err != nil {
		return err
	}

	err = rm.store.InsertResource(ctx, sqlc.InsertResourceParams{
		Uploader: uploaderUUID(userID),
		Size:     counter.n,
		Type:     sqlc.ResourceType(resourceType),
		Hash:     hash,
	})
	if err != nil && !isDuplicateKeyError(err) {
		return err
	}
	return nil
}

// uploaderUUID maps an uploader UUID onto the nullable resources.uploader
// column. A nil UUID (used by read-path repair where no uploading user is
// known) becomes SQL NULL rather than a zero UUID that would violate the
// foreign key.
func uploaderUUID(userID uuid.UUID) pgtype.UUID {
	if userID == uuid.Nil {
		return pgtype.UUID{Valid: false}
	}
	return pgtype.UUID{Bytes: userID, Valid: true}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// GetResource opens the backend object for hash, reconciling the two
// recoverable inconsistent states:
//   - object exists, record missing: the record is rebuilt and the object is
//     returned normally
//   - record exists, object missing: backends.ResourceMissingFromBackend is
//     returned so the caller can produce a distinct, retriable error
func (rm *ResourceManager) GetResource(ctx context.Context, hash string) (io.ReadCloser, error) {
	recordExists, err := rm.store.CheckResource(ctx, hash)
	if err != nil {
		return nil, err
	}

	reader, err := rm.backend.GetResource(ctx, hash)
	if err == nil {
		if !recordExists {
			// File present without a record: repair the record. Best effort:
			// a repair failure must not block serving the readable object.
			if recErr := rm.reconcileRecord(ctx, hash, uuid.Nil); recErr != nil {
				slog.Error("failed to reconcile missing resource record", slog.String("hash", hash), slog.Any("error", recErr))
			}
		}
		return reader, nil
	}
	if !errors.Is(err, backends.ResourceNotFound) {
		return nil, err
	}

	if recordExists {
		return nil, backends.ResourceMissingFromBackend
	}
	return nil, backends.ResourceNotFound
}

func (rm *ResourceManager) GetResourceInfo(ctx context.Context, hash string) (sqlc.Resource, error) {
	return rm.store.GetResource(ctx, hash)
}

// DeleteResource removes the record first and then the backend object, so a
// failure can never leave a dangling object that no record points to.
func (rm *ResourceManager) DeleteResource(ctx context.Context, hash string) error {
	if err := rm.store.DeleteResource(ctx, hash); err != nil {
		return err
	}
	return rm.backend.DeleteResource(ctx, hash)
}

// HasResource reports whether the backend object for hash exists. Prefer
// UploadResource's idempotent checks for the upload path; this remains for
// bulk "show not uploaded" style queries.
func (rm *ResourceManager) HasResource(ctx context.Context, hash string) (bool, error) {
	return rm.backend.HasResource(ctx, hash)
}

func (rm *ResourceManager) HasResources(ctx context.Context, hashes []string) ([]string, error) {
	return rm.backend.HasResources(ctx, hashes)
}

// isDuplicateKeyError recognizes a unique-constraint violation on the resources
// table (PostgreSQL SQLSTATE 23505) as well as the in-memory test store's
// equivalent sentinel.
func isDuplicateKeyError(err error) bool {
	if errors.Is(err, ErrDuplicateResource) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true
	}
	return false
}
