package resources_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/HugeSpaceship/HugeSpaceship/internal/db/sqlc"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/local"
	resourcetesting "github.com/HugeSpaceship/HugeSpaceship/internal/resources/testing"
	"github.com/HugeSpaceship/HugeSpaceship/internal/utils"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMaxSize int64 = 1024 * 1024 // 1 MiB, plenty for test payloads

// validPNG starts with LBP's 3-byte "PNG" magic so GetResourceType resolves
// it to a known, non-UNK type.
var validPNG = append([]byte("PNG"), bytes.Repeat([]byte{0xAB}, 32)...)

// invalidContent has no recognized magic header and resolves to UNK.
var invalidContent = []byte{0x00, 0x01, 0x02, 0x03, 0x04}

func newTestManager(t *testing.T) (*resources.ResourceManager, *local.Backend, *resourcetesting.MemoryStore) {
	t.Helper()
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	store := resourcetesting.NewMemoryStore()
	rm := resources.NewResourceManagerWithBackend(backend, store, testMaxSize)
	return rm, backend, store
}

// failUploadBackend wraps a backend and forces UploadResource to fail.
type failUploadBackend struct {
	backends.ResourceBackend
	failUpload bool
}

func (b *failUploadBackend) UploadResource(ctx context.Context, hash string, r io.Reader, length int64) error {
	if b.failUpload {
		// Drain the body like a real backend would before failing.
		_, _ = io.Copy(io.Discard, r)
		return errors.New("simulated backend upload failure")
	}
	return b.ResourceBackend.UploadResource(ctx, hash, r, length)
}

// failGetBackend forces GetResource to report ResourceNotFound after an
// upload, emulating an object vanishing from the backend.
type failGetBackend struct {
	backends.ResourceBackend
	failGet bool
}

func (b *failGetBackend) GetResource(ctx context.Context, hash string) (io.ReadCloser, error) {
	if b.failGet {
		return nil, backends.ResourceNotFound
	}
	return b.ResourceBackend.GetResource(ctx, hash)
}

func TestUploadResource_HappyPath(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "abc123def456"
	uploader := uuid.New()

	result, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uploader)
	require.NoError(t, err)
	assert.True(t, result.Created)

	// Both halves of the state exist and are readable.
	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.True(t, store.HasRecord(hash))

	reader, err := rm.GetResource(ctx, hash)
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, validPNG, got)

	record, err := rm.GetResourceInfo(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, hash, record.Hash)
	assert.Equal(t, sqlc.ResourceType(utils.PNG), record.ResourceType)
	assert.Equal(t, int64(len(validPNG)), record.Size.Int64)
}

func TestUploadResource_DuplicateIsIdempotent(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "duplicate0001"

	first, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.NoError(t, err)
	assert.True(t, first.Created)

	// Re-uploading the same hash must succeed without writing again and must
	// leave exactly one record.
	second, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.NoError(t, err)
	assert.False(t, second.Created)
	assert.Equal(t, 1, store.Count())

	objects, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.True(t, objects)
}

func TestUploadResource_OversizeRejectedBeforeWrite(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "oversize000001"

	_, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), testMaxSize+1, uuid.New())
	require.ErrorIs(t, err, resources.ErrResourceTooLarge)

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "oversize upload must not touch the backend")
	assert.False(t, store.HasRecord(hash), "oversize upload must not create a record")
}

func TestUploadResource_InvalidTypeRejectedBeforeWrite(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "invalidtype01"

	_, err := rm.UploadResource(ctx, hash, bytes.NewReader(invalidContent), int64(len(invalidContent)), uuid.New())
	require.ErrorIs(t, err, resources.ErrInvalidResource)

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "invalid upload must not touch the backend")
	assert.False(t, store.HasRecord(hash), "invalid upload must not create a record")
}

func TestUploadResource_BackendFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	realBackend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	store := resourcetesting.NewMemoryStore()
	backend := &failUploadBackend{ResourceBackend: realBackend, failUpload: true}
	rm := resources.NewResourceManagerWithBackend(backend, store, testMaxSize)
	hash := "backendfail001"

	_, err = rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.Error(t, err)

	exists, err := realBackend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "failed backend write must leave no object")
	assert.Equal(t, 0, store.Count(), "failed backend write must leave no record")
}

func TestUploadResource_RecordFailureRollsBackObject(t *testing.T) {
	ctx := context.Background()
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	store := resourcetesting.NewMemoryStore()
	store.FailInsert = func(_ string) error { return errors.New("simulated insert failure") }
	rm := resources.NewResourceManagerWithBackend(backend, store, testMaxSize)
	hash := "insertfail001"

	_, err = rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.Error(t, err)

	// The object written before the failed insert must have been rolled back so
	// we never keep a file without a record.
	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "orphaned object must be deleted after record insert failure")
	assert.Equal(t, 0, store.Count())
}

func TestUploadResource_VerifyFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	realBackend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	store := resourcetesting.NewMemoryStore()
	backend := &failGetBackend{ResourceBackend: realBackend, failGet: true}
	rm := resources.NewResourceManagerWithBackend(backend, store, testMaxSize)
	hash := "verifyfail001"

	_, err = rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.Error(t, err)

	assert.False(t, store.HasRecord(hash), "record must be removed when the written object cannot be read back")

	// failGetBackend only fakes GetResource; the real object still exists on
	// disk and must have been rolled back as well.
	exists, err := realBackend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "unverified object must be removed so no half-written state remains")
}

func TestUploadResource_OrphanedObjectGetsRecord(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "orphanfile001"

	// Simulate "file exists in backend, no database record".
	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG))))
	assert.False(t, store.HasRecord(hash))

	result, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.NoError(t, err)
	assert.False(t, result.Created, "existing object must not be rewritten")
	assert.True(t, store.HasRecord(hash), "missing record must be rebuilt")
	assert.Equal(t, 1, store.Count())

	record, err := store.GetResource(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, int64(len(validPNG)), record.Size.Int64)
}

func TestUploadResource_MissingObjectIsRewritten(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "missingobj01"

	// Seed a record without a backing object.
	require.NoError(t, store.InsertResource(ctx, sqlc.InsertResourceParams{
		Uploader: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Size:     int64(len(validPNG)),
		Type:     sqlc.ResourceType(utils.PNG),
		Hash:     hash,
	}))
	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	require.False(t, exists)

	result, err := rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
	require.NoError(t, err)
	assert.False(t, result.Created, "no second record should be created")
	assert.Equal(t, 1, store.Count())

	exists, err = backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.True(t, exists, "missing object must be rewritten")
}

func TestGetResource_RecordWithoutFileReturnsDistinctError(t *testing.T) {
	rm, _, store := newTestManager(t)
	ctx := context.Background()
	hash := "ghostrecord1"

	require.NoError(t, store.InsertResource(ctx, sqlc.InsertResourceParams{
		Uploader: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Size:     10,
		Type:     sqlc.ResourceType(utils.PNG),
		Hash:     hash,
	}))

	_, err := rm.GetResource(ctx, hash)
	require.ErrorIs(t, err, backends.ResourceMissingFromBackend)
}

func TestGetResource_NeitherRecordNorFileReturnsNotFound(t *testing.T) {
	rm, _, _ := newTestManager(t)
	ctx := context.Background()

	_, err := rm.GetResource(ctx, "doesnotexist0")
	require.ErrorIs(t, err, backends.ResourceNotFound)
}

func TestGetResource_FileWithoutRecordIsReconciledAndServed(t *testing.T) {
	rm, backend, store := newTestManager(t)
	ctx := context.Background()
	hash := "ghostfile001"

	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG))))
	require.False(t, store.HasRecord(hash))

	reader, err := rm.GetResource(ctx, hash)
	require.NoError(t, err, "a readable backend file must be served even with no record")
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, validPNG, got)

	assert.True(t, store.HasRecord(hash), "read path must rebuild the missing record")
}

func TestConcurrentUploads_SingleRecordAllSucceed(t *testing.T) {
	rm, _, store := newTestManager(t)
	ctx := context.Background()
	hash := "concurrent001"

	const goroutines = 16
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	results := make([]resources.UploadResult, goroutines)
	start := make(chan struct{})

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = rm.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG)), uuid.New())
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		assert.NoError(t, err)
	}
	assert.Equal(t, 1, store.Count(), "concurrent uploads of one hash must converge to a single record")

	created := 0
	for _, r := range results {
		if r.Created {
			created++
		}
	}
	assert.Equal(t, 1, created, "exactly one request should perform the write")
}
