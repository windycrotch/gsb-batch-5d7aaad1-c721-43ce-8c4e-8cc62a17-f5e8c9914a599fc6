package resources_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/HugeSpaceship/HugeSpaceship/internal/db/sqlc"
	"github.com/HugeSpaceship/HugeSpaceship/internal/http/api/game_api/controllers/resources"
	"github.com/HugeSpaceship/HugeSpaceship/internal/model/auth"
	"github.com/HugeSpaceship/HugeSpaceship/internal/resources/backends/local"
	resourcetesting "github.com/HugeSpaceship/HugeSpaceship/internal/resources/testing"
	"github.com/HugeSpaceship/HugeSpaceship/internal/utils"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resman "github.com/HugeSpaceship/HugeSpaceship/internal/resources"
)

const handlerTestMaxSize int64 = 1024

// validPNG starts with LBP's 3-byte "PNG" magic so GetResourceType resolves
// it to a known, non-UNK type.
var validPNG = append([]byte("PNG"), bytes.Repeat([]byte{0xAB}, 16)...)

// invalidContent has no recognized magic header and resolves to UNK.
var invalidContent = []byte{0x00, 0x01, 0x02, 0x03, 0x04}

func setupHandlerRouter(t *testing.T) (*chi.Mux, *local.Backend, *resourcetesting.MemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	backend, err := local.NewBackend(dir)
	require.NoError(t, err)
	store := resourcetesting.NewMemoryStore()
	rm := resman.NewResourceManagerWithBackend(backend, store, handlerTestMaxSize)

	r := chi.NewRouter()
	withSession := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			ctx := context.WithValue(req.Context(), "session", auth.Session{UserID: uuid.New()})
			handler(w, req.WithContext(ctx))
		}
	}
	r.Post("/upload/{hash}", withSession(resources.UploadResources(rm)))
	r.Get("/r/{hash}", resources.GetResourceHandler(rm))
	return r, backend, store, dir
}

// objectNames lists the finished backend objects, excluding temp fragments.
func objectNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || strings.Contains(entry.Name(), ".upload-") {
			continue
		}
		names = append(names, entry.Name())
	}
	return names
}

func doUpload(t *testing.T, r http.Handler, hash string, body []byte, declaredLength int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/upload/"+hash, bytes.NewReader(body))
	req.ContentLength = declaredLength
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestUploadHandler_CreatedThenIdempotentReplay(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	hash := "handlerdup01"

	first := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
	assert.Equal(t, http.StatusCreated, first.Code)

	// Repeated upload of the same hash succeeds without a second write.
	second := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
	assert.Equal(t, http.StatusOK, second.Code)

	assert.Equal(t, 1, store.Count())
	exists, err := backend.HasResource(context.Background(), hash)
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestUploadHandler_OversizeRejectedWithNoSideEffects(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	hash := "handlerbig01"

	w := doUpload(t, r, hash, validPNG, handlerTestMaxSize+1)
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)

	exists, err := backend.HasResource(context.Background(), hash)
	require.NoError(t, err)
	assert.False(t, exists)
	assert.False(t, store.HasRecord(hash))
}

func TestUploadHandler_InvalidTypeRejectedWithNoSideEffects(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	hash := "handlerbad01"

	w := doUpload(t, r, hash, invalidContent, int64(len(invalidContent)))
	assert.Equal(t, http.StatusBadRequest, w.Code)

	exists, err := backend.HasResource(context.Background(), hash)
	require.NoError(t, err)
	assert.False(t, exists)
	assert.False(t, store.HasRecord(hash))
}

func TestUploadHandler_InvalidHashRejected(t *testing.T) {
	r, _, store, dir := setupHandlerRouter(t)

	w := doUpload(t, r, "not-a-valid-hash!", validPNG, int64(len(validPNG)))
	assert.Equal(t, http.StatusBadRequest, w.Code)

	assert.Equal(t, 0, store.Count())
	// Nothing should have been written into the backend directory.
	assert.Empty(t, objectNames(t, dir))
}

func TestUploadHandler_InsertFailureIsRetriableAndLeavesNothing(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	store.FailInsert = func(_ string) error { return assert.AnError }
	hash := "handlerfail01"

	w := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "backend/record failures must surface as a retriable error")

	exists, err := backend.HasResource(context.Background(), hash)
	require.NoError(t, err)
	assert.False(t, exists, "failed upload must roll the backend object back")
	assert.False(t, store.HasRecord(hash))
}

func TestUploadHandler_ConcurrentSameHash(t *testing.T) {
	r, _, store, _ := setupHandlerRouter(t)
	hash := "handlerconc01"

	const goroutines = 12
	start := make(chan struct{})
	codes := make([]int, goroutines)
	done := make(chan struct{}, goroutines)

	for i := 0; i < goroutines; i++ {
		go func(i int) {
			<-start
			w := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
			codes[i] = w.Code
			done <- struct{}{}
		}(i)
	}
	close(start)
	for i := 0; i < goroutines; i++ {
		<-done
	}

	for _, code := range codes {
		assert.Contains(t, []int{http.StatusCreated, http.StatusOK}, code)
	}
	assert.Equal(t, 1, store.Count(), "concurrent uploads must converge to one record")
}

func TestGetHandler_ServesExistingResource(t *testing.T) {
	r, _, _, _ := setupHandlerRouter(t)
	hash := "handlerget01"

	upload := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
	require.Equal(t, http.StatusCreated, upload.Code)

	req := httptest.NewRequest(http.MethodGet, "/r/"+hash, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	body, err := io.ReadAll(w.Body)
	require.NoError(t, err)
	assert.Equal(t, validPNG, body)
}

func TestGetHandler_MissingReturnsNotFound(t *testing.T) {
	r, _, _, _ := setupHandlerRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/r/nonexistent00", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestGetHandler_RecordWithoutFileReturnsConflict(t *testing.T) {
	r, _, store, _ := setupHandlerRouter(t)
	hash := "handlerghost1"
	ctx := context.Background()

	require.NoError(t, store.InsertResource(ctx, sqlc.InsertResourceParams{
		Uploader: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Size:     int64(len(validPNG)),
		Type:     sqlc.ResourceType(utils.PNG),
		Hash:     hash,
	}))

	req := httptest.NewRequest(http.MethodGet, "/r/"+hash, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// Distinguishable from 404: the record exists but the file is gone.
	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestGetHandler_FileWithoutRecordIsServedAndRepaired(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	hash := "handlerorphan1"
	ctx := context.Background()

	require.NoError(t, backend.UploadResource(ctx, hash, bytes.NewReader(validPNG), int64(len(validPNG))))
	require.False(t, store.HasRecord(hash))

	req := httptest.NewRequest(http.MethodGet, "/r/"+hash, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "a readable backend file must be served without a record")
	body, err := io.ReadAll(w.Body)
	require.NoError(t, err)
	assert.Equal(t, validPNG, body)
	assert.True(t, store.HasRecord(hash), "the read must rebuild the missing record")
}

func TestRecovery_UploadAfterLostFileRestoresConsistency(t *testing.T) {
	r, backend, store, _ := setupHandlerRouter(t)
	hash := "handlerrecov1"
	ctx := context.Background()

	// Initial healthy upload.
	require.Equal(t, http.StatusCreated, doUpload(t, r, hash, validPNG, int64(len(validPNG))).Code)

	// The backend loses the file while the record survives.
	require.NoError(t, backend.DeleteResource(ctx, hash))
	require.True(t, store.HasRecord(hash))

	// GET reports the distinguishable error rather than an empty response.
	getReq := httptest.NewRequest(http.MethodGet, "/r/"+hash, nil)
	getW := httptest.NewRecorder()
	r.ServeHTTP(getW, getReq)
	require.Equal(t, http.StatusConflict, getW.Code)

	// A re-upload repairs the object while keeping the single record.
	reupload := doUpload(t, r, hash, validPNG, int64(len(validPNG)))
	assert.Equal(t, http.StatusOK, reupload.Code)
	assert.Equal(t, 1, store.Count())

	// And the resource is readable again.
	getReq2 := httptest.NewRequest(http.MethodGet, "/r/"+hash, nil)
	getW2 := httptest.NewRecorder()
	r.ServeHTTP(getW2, getReq2)
	require.Equal(t, http.StatusOK, getW2.Code)
}
