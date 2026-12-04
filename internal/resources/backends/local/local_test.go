package local_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/local"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var payload = []byte("PNG" + strings.Repeat("x", 64))

func TestUploadAndGetRoundTrip(t *testing.T) {
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	hash := "roundtrip01"

	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(payload), int64(len(payload))))

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.True(t, exists)

	reader, err := backend.GetResource(ctx, hash)
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, payload, got)
}

func TestUploadExistingObjectIsNotOverwritten(t *testing.T) {
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	hash := "keepme00001"

	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(payload), int64(len(payload))))
	other := []byte("LVLtotally different content")
	// A duplicate upload must succeed without truncating/replacing the object.
	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(other), int64(len(other))))

	reader, err := backend.GetResource(ctx, hash)
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, payload, got, "existing object must remain untouched")
}

func TestSizeMismatchLeavesNoObjectAndNoTempFile(t *testing.T) {
	dir := t.TempDir()
	backend, err := local.NewBackend(dir)
	require.NoError(t, err)
	ctx := context.Background()
	hash := "sizemismat1"

	err = backend.UploadResource(ctx, hash, bytes.NewReader(payload), int64(len(payload)+10))
	require.Error(t, err)

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists, "a failed upload must not leave an object")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".upload-", "temp fragments must be cleaned up on failure")
	}
}

func TestFailingReaderLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	backend, err := local.NewBackend(dir)
	require.NoError(t, err)
	ctx := context.Background()
	hash := "readfail001"

	err = backend.UploadResource(ctx, hash, &failingReader{}, 32)
	require.Error(t, err)

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "no temp fragments may survive a failed write")
}

func TestGetMissingReturnsResourceNotFound(t *testing.T) {
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)

	_, err = backend.GetResource(context.Background(), "missing0001")
	assert.ErrorIs(t, err, backends.ResourceNotFound)
}

func TestDeleteIsIdempotent(t *testing.T) {
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()
	hash := "deleteme001"

	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(payload), int64(len(payload))))
	require.NoError(t, backend.DeleteResource(ctx, hash))
	// Deleting an already absent object is not an error so rollback paths stay simple.
	require.NoError(t, backend.DeleteResource(ctx, hash))

	exists, err := backend.HasResource(ctx, hash)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestHasResourcesReturnsOnlyMissingHashes(t *testing.T) {
	backend, err := local.NewBackend(t.TempDir())
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, backend.UploadResource(ctx, "present001", bytes.NewReader(payload), int64(len(payload))))

	missing, err := backend.HasResources(ctx, []string{"present001", "absent0001", "absent0002"})
	require.NoError(t, err)
	assert.Equal(t, []string{"absent0001", "absent0002"}, missing)
}

func TestNewBackendCreatesRootDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "resource-root")
	backend, err := local.NewBackend(dir)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	require.NoError(t, backend.UploadResource(context.Background(), "h", bytes.NewReader(payload), int64(len(payload))))
}

type failingReader struct{}

func (f *failingReader) Read(_ []byte) (int, error) {
	return 0, errors.New("simulated read failure")
}
