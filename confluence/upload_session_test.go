package confluence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// uploadTestFile is a single file in a test upload.
type uploadTestFile struct {
	filename string
	content  []byte
}

// uploadTestEnv wires a real Handler to a real torrent.Client backed by a
// temp file storage, served over httptest. The same storage implementation is
// used by the Handler's upload writer and the torrent client's read path,
// mirroring main.go's wiring.
type uploadTestEnv struct {
	t       *testing.T
	h       *Handler
	tc      *torrent.Client
	srv     *httptest.Server
	metaDir string
	dataDir string
	store   storage.ClientImplCloser
}

func newUploadTestEnv(t *testing.T) *uploadTestEnv {
	t.Helper()
	return newUploadTestEnvWithMetaStorage(t, nil)
}

func newUploadTestEnvWithMetaStorage(t *testing.T, metaStore MetainfoStorage) *uploadTestEnv {
	t.Helper()
	root := t.TempDir()
	metaDir := filepath.Join(root, "metainfo")
	dataDir := filepath.Join(root, "pieces")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir meta: %v", err)
	}
	store := storage.NewFileByInfoHash(dataDir)
	cfg := torrent.NewDefaultClientConfig()
	cfg.NoDHT = true
	cfg.DisableTCP = true
	cfg.DisableUTP = true
	cfg.DisablePEX = true
	cfg.DefaultStorage = store
	cfg.SetListenAddr("127.0.0.1:0")
	tc, err := torrent.NewClient(cfg)
	if err != nil {
		_ = store.Close()
		t.Fatalf("torrent.NewClient: %v", err)
	}
	metaDirPtr := metaDir
	h := &Handler{
		TC:      tc,
		Storage: storage.NewClient(store),
		// Pre-create the manager so test goroutines and handler goroutines
		// share one mutex-protected table from the start.
		Uploads: NewUploadManager(),
		// Mirror main.go's FileDir cleanup wiring: a failed commit removes
		// the infohash-scoped piece directory.
		RemoveUploadArtifacts: func(_ context.Context, ih metainfo.Hash) error {
			return os.RemoveAll(filepath.Join(dataDir, ih.HexString()))
		},
	}
	if metaStore != nil {
		h.MetainfoStorageInterface = metaStore
	} else {
		h.MetainfoCacheDir = &metaDirPtr
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		_ = tc.Close()
		_ = store.Close()
	})
	return &uploadTestEnv{
		t:       t,
		h:       h,
		tc:      tc,
		srv:     srv,
		metaDir: metaDir,
		dataDir: dataDir,
		store:   store,
	}
}

// installHooks replaces the hook set under the handler's hook lock. Tests
// install hooks before triggering upload traffic.
func (e *uploadTestEnv) installHooks(hooks UploadHookSet) {
	e.h.hooksMu.Lock()
	defer e.h.hooksMu.Unlock()
	e.h.UploadHooks = hooks
}

func deterministicContent(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	_, _ = r.Read(b)
	return b
}

// buildUploadMultipart encodes a multipart upload body with the given form
// name and files, using the same field names as the production UI/API. File
// names may contain '/' to carry in-torrent directory paths.
func buildUploadMultipart(t *testing.T, name string, files []uploadTestFile) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if name != "" {
		if err := mw.WriteField("name", name); err != nil {
			t.Fatalf("write name field: %v", err)
		}
	}
	for _, f := range files {
		fw, err := mw.CreateFormFile("files", f.filename)
		if err != nil {
			t.Fatalf("create form file %q: %v", f.filename, err)
		}
		if _, err := fw.Write(f.content); err != nil {
			t.Fatalf("write file %q: %v", f.filename, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return &buf, mw.FormDataContentType()
}

// expectedUploadInfohash replicates the handler's info construction and
// piece hashing so tests can address an upload before its response arrives.
func expectedUploadInfohash(t *testing.T, name string, files []uploadTestFile) metainfo.Hash {
	t.Helper()
	info := &metainfo.Info{Name: name}
	var total int64
	var concat bytes.Buffer
	for _, f := range files {
		parts := strings.Split(f.filename, "/")
		info.Files = append(info.Files, metainfo.FileInfo{
			Length:   int64(len(f.content)),
			Path:     parts,
			PathUtf8: parts,
		})
		total += int64(len(f.content))
		concat.Write(f.content)
	}
	info.PieceLength = metainfo.ChoosePieceLength(total)
	pieces, err := metainfo.GeneratePieces(bytes.NewReader(concat.Bytes()), info.PieceLength, nil)
	if err != nil {
		t.Fatalf("generate pieces: %v", err)
	}
	info.Pieces = pieces
	mi := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
	return mi.HashInfoBytes()
}

func (e *uploadTestEnv) uploadRequest(t *testing.T, ctx context.Context, name string, files []uploadTestFile) *http.Request {
	t.Helper()
	body, contentType := buildUploadMultipart(t, name, files)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+"/upload", body)
	if err != nil {
		t.Fatalf("new upload request: %v", err)
	}
	req.Header.Set("Content-Type", contentType)
	return req
}

func (e *uploadTestEnv) urlFor(path string, q url.Values) string {
	u := e.srv.URL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func httpGetOK(t *testing.T, url string) *http.Response {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func readAllBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return b
}

func eventually(t *testing.T, timeout, interval time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(interval)
	}
	t.Fatal("condition not met before timeout")
}

func (e *uploadTestEnv) waitSessionGone(ih metainfo.Hash) {
	e.t.Helper()
	eventually(e.t, 10*time.Second, 20*time.Millisecond, func() bool {
		return e.h.Uploads.Get(ih) == nil
	})
}

// assertReadBackConsistent verifies A1/A6: /info returns the published info
// bytes, /metainfo carries the same info hash/bytes, both /data route shapes
// and HTTP ranges return the exact uploaded bytes, and /fileState accounts
// for every byte.
func (e *uploadTestEnv) assertReadBackConsistent(t *testing.T, ih metainfo.Hash, files []uploadTestFile, wantInfoBytes []byte) {
	t.Helper()
	infoResp := httpGetOK(t, e.urlFor("/info", url.Values{"ih": {ih.HexString()}}))
	if infoResp.StatusCode != http.StatusOK {
		t.Fatalf("/info status %d", infoResp.StatusCode)
	}
	infoBytes := readAllBody(t, infoResp)
	if wantInfoBytes != nil && !bytes.Equal(infoBytes, wantInfoBytes) {
		t.Fatal("/info bytes differ from the uploaded metainfo InfoBytes")
	}

	miResp := httpGetOK(t, e.urlFor("/metainfo", url.Values{"ih": {ih.HexString()}}))
	if miResp.StatusCode != http.StatusOK {
		t.Fatalf("/metainfo status %d", miResp.StatusCode)
	}
	mi, err := metainfo.Load(bytes.NewReader(readAllBody(t, miResp)))
	if err != nil {
		t.Fatalf("decode /metainfo: %v", err)
	}
	if mi.HashInfoBytes() != ih {
		t.Fatalf("/metainfo hash %s != upload hash %s", mi.HashInfoBytes(), ih)
	}
	if wantInfoBytes != nil && !bytes.Equal(mi.InfoBytes, wantInfoBytes) {
		t.Fatal("/metainfo InfoBytes differ from the uploaded info")
	}

	var concat bytes.Buffer
	for _, f := range files {
		concat.Write(f.content)
		q := url.Values{"ih": {ih.HexString()}, "path": {f.filename}}

		dataResp := httpGetOK(t, e.urlFor("/data", q))
		if dataResp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(dataResp.Body)
			dataResp.Body.Close()
			t.Fatalf("/data?path=%s status %d: %s", f.filename, dataResp.StatusCode, b)
		}
		got := readAllBody(t, dataResp)
		if !bytes.Equal(got, f.content) {
			t.Fatalf("/data for %q returned %d bytes, want %d", f.filename, len(got), len(f.content))
		}

		pathURL := e.srv.URL + "/data/infohash/" + ih.HexString() + "/" + f.filename
		pathResp := httpGetOK(t, pathURL)
		if pathResp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(pathResp.Body)
			pathResp.Body.Close()
			t.Fatalf("path-style /data for %s status %d: %s", f.filename, pathResp.StatusCode, b)
		}
		pathBody := readAllBody(t, pathResp)
		if !bytes.Equal(pathBody, f.content) {
			t.Fatalf("path-style /data for %q mismatches content", f.filename)
		}

		rangeReq, err := http.NewRequest(http.MethodGet, e.urlFor("/data", q), nil)
		if err != nil {
			t.Fatal(err)
		}
		start, end := int64(10), int64(99)
		if int64(len(f.content)) > 200 {
			rangeReq.Header.Set("Range", "bytes=10-99")
		} else {
			start, end = 0, int64(len(f.content)-1)
			rangeReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		}
		rangeResp, err := http.DefaultClient.Do(rangeReq)
		if err != nil {
			t.Fatalf("range request: %v", err)
		}
		rangeBody := readAllBody(t, rangeResp)
		wantRange := f.content[start : end+1]
		if rangeResp.StatusCode != http.StatusPartialContent {
			t.Fatalf("range status %d, want 206", rangeResp.StatusCode)
		}
		if !bytes.Equal(rangeBody, wantRange) {
			t.Fatalf("range body for %q mismatches", f.filename)
		}

		fsResp := httpGetOK(t, e.urlFor("/fileState", url.Values{
			"ih":   {ih.HexString()},
			"path": {f.filename},
		}))
		if fsResp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(fsResp.Body)
			fsResp.Body.Close()
			t.Fatalf("/fileState for %s status %d: %s", f.filename, fsResp.StatusCode, b)
		}
		var states []struct {
			Bytes int64 `json:"Bytes"`
		}
		if err := json.NewDecoder(fsResp.Body).Decode(&states); err != nil {
			fsResp.Body.Close()
			t.Fatalf("decode /fileState: %v", err)
		}
		fsResp.Body.Close()
		if len(states) == 0 {
			t.Fatalf("/fileState for %s returned no piece states", f.filename)
		}
		var accounted int64
		for _, st := range states {
			accounted += st.Bytes
		}
		if accounted != int64(len(f.content)) {
			t.Fatalf("/fileState bytes for %s sum %d, want file length %d", f.filename, accounted, len(f.content))
		}
	}

	wholeResp := httpGetOK(t, e.urlFor("/data", url.Values{"ih": {ih.HexString()}}))
	if wholeResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(wholeResp.Body)
		wholeResp.Body.Close()
		t.Fatalf("whole-torrent /data status %d: %s", wholeResp.StatusCode, b)
	}
	wholeBody := readAllBody(t, wholeResp)
	if !bytes.Equal(wholeBody, concat.Bytes()) {
		t.Fatal("whole-torrent /data does not match concatenated upload content")
	}
}

type uploadResult struct {
	status int
	body   []byte
	err    error
}

func runUploadAsync(e *uploadTestEnv, ctx context.Context, name string, files []uploadTestFile) <-chan uploadResult {
	ch := make(chan uploadResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(e.uploadRequest(e.t, ctx, name, files))
		if err != nil {
			ch <- uploadResult{err: err}
			return
		}
		body := readAllBody(e.t, resp)
		ch <- uploadResult{status: resp.StatusCode, body: body}
	}()
	return ch
}

// TestUploadSessionSuccessConsistency covers A1/A6/A7: a real HTTP upload
// through the production Handler, followed by byte-for-byte verification via
// /info, /metainfo, both /data route shapes, ranges and /fileState.
func TestUploadSessionSuccessConsistency(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{
		{filename: "docs/readme.txt", content: deterministicContent(1, 200*1024+123)},
		{filename: "data/blob.bin", content: deterministicContent(2, 300*1024+77)},
	}
	name := "session-test-root"
	ih := expectedUploadInfohash(t, name, files)

	resp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("upload request: %v", err)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/x-bittorrent") {
		t.Fatalf("upload Content-Type = %q, want application/x-bittorrent", ct)
	}
	upBody := readAllBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status %d: %s", resp.StatusCode, upBody)
	}
	upMI, err := metainfo.Load(bytes.NewReader(upBody))
	if err != nil {
		t.Fatalf("decode upload response as metainfo: %v", err)
	}
	if upMI.HashInfoBytes() != ih {
		t.Fatalf("upload infohash %s != expected %s", upMI.HashInfoBytes(), ih)
	}

	e.assertReadBackConsistent(t, ih, files, upMI.InfoBytes)

	sess := e.h.Uploads.Get(ih)
	if sess == nil || !sess.Committed() {
		t.Fatal("expected a committed session to remain registered")
	}
}

// TestUploadSessionInProgressNotReady covers A2: while the leader is blocked
// mid-upload, every read route returns an explicit not-ready status rather
// than partial bytes; after completion the same routes serve full content.
func TestUploadSessionInProgressNotReady(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "big.bin", content: deterministicContent(3, 1<<20)}}
	name := "in-progress-root"
	ih := expectedUploadInfohash(t, name, files)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	e.installHooks(UploadHookSet{
		BeforePieceWrite: func(_ context.Context, pieceIndex int) error {
			if pieceIndex == 0 {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return nil
		},
	})

	resultCh := runUploadAsync(e, context.Background(), name, files)

	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("leader never reached piece writing")
	}
	if sess := e.h.Uploads.Get(ih); sess == nil || sess.Committed() {
		t.Fatal("expected an active (uncommitted) session")
	}

	probes := []string{
		e.urlFor("/info", url.Values{"ih": {ih.HexString()}}),
		e.urlFor("/info", url.Values{"ih": {ih.HexString()}, "nowait": {"1"}}),
		e.urlFor("/metainfo", url.Values{"ih": {ih.HexString()}}),
		e.urlFor("/metainfo", url.Values{"ih": {ih.HexString()}, "nowait": {"1"}}),
		e.urlFor("/data", url.Values{"ih": {ih.HexString()}, "path": {"big.bin"}}),
		e.urlFor("/fileState", url.Values{"ih": {ih.HexString()}, "path": {"big.bin"}}),
		e.srv.URL + "/data/infohash/" + ih.HexString() + "/big.bin",
	}
	for _, u := range probes {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatalf("probe %s: %v", u, err)
		}
		body := readAllBody(t, resp)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("during upload %s: status %d, want 503; body=%s", u, resp.StatusCode, body)
		}
		if !strings.Contains(strings.ToLower(string(body)), "not complete") {
			t.Fatalf("during upload %s: body does not explain not-ready: %s", u, body)
		}
		if ra := resp.Header.Get("Retry-After"); ra != "1" {
			t.Fatalf("during upload %s: Retry-After = %q, want 1", u, ra)
		}
	}

	close(release)
	select {
	case res := <-resultCh:
		if res.err != nil {
			t.Fatalf("upload after release: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("upload status %d: %s", res.status, res.body)
		}
		completedMI, err := metainfo.Load(bytes.NewReader(res.body))
		if err != nil {
			t.Fatalf("decode completed upload response: %v", err)
		}
		e.assertReadBackConsistent(t, ih, files, completedMI.InfoBytes)
	case <-time.After(30 * time.Second):
		t.Fatal("upload did not complete after release")
	}
}

// TestUploadSessionFailureCleansUpAndRetry covers A3/A5/A8 with an injected
// staging write failure mid-batch: the HTTP call fails, the private staging
// directory and any metainfo are removed, reads report not-ready, and a retry
// of the same info-hash succeeds with consistent content.
func TestUploadSessionFailureCleansUpAndRetry(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "fail.bin", content: deterministicContent(4, 512*1024)}}
	name := "fail-root"
	ih := expectedUploadInfohash(t, name, files)

	stageDirCh := make(chan string, 1)
	var faultOnce atomic.Bool
	e.installHooks(UploadHookSet{
		StageDirectory: func(_ metainfo.Hash, dir string) {
			select {
			case stageDirCh <- dir:
			default:
			}
		},
		BeforePieceWrite: func(_ context.Context, pieceIndex int) error {
			if pieceIndex == 2 && faultOnce.CompareAndSwap(false, true) {
				return errors.New("injected piece write failure")
			}
			return nil
		},
	})

	resp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("upload request returned transport error: %v", err)
	}
	body := readAllBody(t, resp)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("failing upload status %d, want 500; body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "injected piece write failure") {
		t.Fatalf("error response should surface the failure cause: %s", body)
	}

	var stageDir string
	select {
	case stageDir = <-stageDirCh:
	case <-time.After(10 * time.Second):
		t.Fatal("staging directory hook never fired")
	}
	eventually(t, 5*time.Second, 20*time.Millisecond, func() bool {
		_, err := os.Stat(stageDir)
		return os.IsNotExist(err)
	})
	e.waitSessionGone(ih)

	metaFile := filepath.Join(e.metaDir, ih.HexString()+".torrent")
	if _, err := os.Stat(metaFile); !os.IsNotExist(err) {
		t.Fatalf("metainfo %s should have been cleaned up (stat err=%v)", metaFile, err)
	}
	canonIHDir := filepath.Join(e.dataDir, ih.HexString())
	if _, err := os.Stat(canonIHDir); !os.IsNotExist(err) {
		t.Fatalf("canonical piece dir %s should not exist after staging failure (stat err=%v)", canonIHDir, err)
	}

	infoResp := httpGetOK(t, e.urlFor("/info", url.Values{"ih": {ih.HexString()}, "nowait": {"1"}}))
	if infoResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post-failure /info nowait status %d, want 202", infoResp.StatusCode)
	}
	readAllBody(t, infoResp)
	metaResp := httpGetOK(t, e.urlFor("/metainfo", url.Values{"ih": {ih.HexString()}, "nowait": {"1"}}))
	if metaResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post-failure /metainfo nowait status %d, want 202", metaResp.StatusCode)
	}
	readAllBody(t, metaResp)

	retryResp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("retry upload transport error: %v", err)
	}
	retryBody := readAllBody(t, retryResp)
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retry upload status %d: %s", retryResp.StatusCode, retryBody)
	}
	retryMI, err := metainfo.Load(bytes.NewReader(retryBody))
	if err != nil {
		t.Fatalf("decode retry response: %v", err)
	}
	if retryMI.HashInfoBytes() != ih {
		t.Fatalf("retry hash %s != %s", retryMI.HashInfoBytes(), ih)
	}
	e.assertReadBackConsistent(t, ih, files, retryMI.InfoBytes)
}

// TestUploadSessionCancelCleansUpAndRetry covers A3's cancellation hazard:
// the client aborts mid-write; the leader observes cancellation, discards the
// staging area and deregisters the session; subsequent reads do not see
// partial data and a retry succeeds.
func TestUploadSessionCancelCleansUpAndRetry(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "cancel.bin", content: deterministicContent(5, 768*1024)}}
	name := "cancel-root"
	ih := expectedUploadInfohash(t, name, files)

	entered := make(chan struct{})
	stageDirCh := make(chan string, 1)
	var armOnce sync.Once
	e.installHooks(UploadHookSet{
		StageDirectory: func(_ metainfo.Hash, dir string) {
			select {
			case stageDirCh <- dir:
			default:
			}
		},
		BeforePieceWrite: func(ctx context.Context, pieceIndex int) error {
			if pieceIndex != 0 {
				return nil
			}
			armed := false
			armOnce.Do(func() {
				armed = true
				close(entered)
			})
			if !armed {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		},
	})

	clientCtx, cancelClient := context.WithCancel(context.Background())
	req := e.uploadRequest(t, clientCtx, name, files)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		errCh <- err
	}()

	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("cancel test: leader never started writing pieces")
	}
	var stageDir string
	select {
	case stageDir = <-stageDirCh:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel test: staging hook never fired")
	}

	cancelClient()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled upload client error = %v, want context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("canceled upload request did not return")
	}

	e.waitSessionGone(ih)
	eventually(t, 5*time.Second, 20*time.Millisecond, func() bool {
		_, err := os.Stat(stageDir)
		return os.IsNotExist(err)
	})
	if _, err := os.Stat(filepath.Join(e.metaDir, ih.HexString()+".torrent")); !os.IsNotExist(err) {
		t.Fatal("canceled upload must not leave a metainfo file")
	}
	if _, err := os.Stat(filepath.Join(e.dataDir, ih.HexString())); !os.IsNotExist(err) {
		t.Fatal("canceled upload must not leave canonical piece data")
	}

	infoResp := httpGetOK(t, e.urlFor("/info", url.Values{"ih": {ih.HexString()}, "nowait": {"1"}}))
	if infoResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post-cancel /info nowait status %d, want 202", infoResp.StatusCode)
	}
	readAllBody(t, infoResp)

	retryResp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("post-cancel retry transport error: %v", err)
	}
	retryBody := readAllBody(t, retryResp)
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("post-cancel retry status %d: %s", retryResp.StatusCode, retryBody)
	}
	retryMI, err := metainfo.Load(bytes.NewReader(retryBody))
	if err != nil {
		t.Fatalf("decode post-cancel retry: %v", err)
	}
	e.assertReadBackConsistent(t, ih, files, retryMI.InfoBytes)
}

// TestUploadSessionConcurrentSameInfohash covers A4: two overlapping uploads
// of the same info-hash produce exactly one leader and one piece-write batch;
// the waiter coalesces onto the leader and both receive the same result.
func TestUploadSessionConcurrentSameInfohash(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "concurrent.bin", content: deterministicContent(9, 256*1024)}}
	name := "concurrent-root"
	ih := expectedUploadInfohash(t, name, files)

	var leaders, waiterJoins, pieceZeroWrites int64
	entered := make(chan struct{})
	release := make(chan struct{})
	waiterJoined := make(chan struct{}, 2)
	var enteredOnce sync.Once
	e.installHooks(UploadHookSet{
		SessionStarted: func(metainfo.Hash) { atomic.AddInt64(&leaders, 1) },
		WaiterJoined: func(metainfo.Hash) {
			atomic.AddInt64(&waiterJoins, 1)
			select {
			case waiterJoined <- struct{}{}:
			default:
			}
		},
		BeforePieceWrite: func(_ context.Context, pieceIndex int) error {
			if pieceIndex == 0 {
				atomic.AddInt64(&pieceZeroWrites, 1)
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return nil
		},
	})

	ch1 := runUploadAsync(e, context.Background(), name, files)
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent test: leader never started")
	}
	ch2 := runUploadAsync(e, context.Background(), name, files)
	select {
	case <-waiterJoined:
	case <-time.After(15 * time.Second):
		t.Fatal("second concurrent upload did not join the leader session")
	}

	close(release)
	results := make([]uploadResult, 0, 2)
	for _, ch := range []<-chan uploadResult{ch1, ch2} {
		select {
		case r := <-ch:
			results = append(results, r)
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for concurrent upload results")
		}
	}
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("concurrent upload %d transport error: %v", i, r.err)
		}
		if r.status != http.StatusOK {
			t.Fatalf("concurrent upload %d status %d body=%s", i, r.status, r.body)
		}
		mi, err := metainfo.Load(bytes.NewReader(r.body))
		if err != nil {
			t.Fatalf("concurrent upload %d response not metainfo: %v", i, err)
		}
		if mi.HashInfoBytes() != ih {
			t.Fatalf("concurrent upload %d hash %s != %s", i, mi.HashInfoBytes(), ih)
		}
	}

	if got := atomic.LoadInt64(&leaders); got != 1 {
		t.Fatalf("leader sessions = %d, want exactly 1 (no interleaved leadership)", got)
	}
	if got := atomic.LoadInt64(&waiterJoins); got != 1 {
		t.Fatalf("waiter joins = %d, want exactly 1", got)
	}
	if got := atomic.LoadInt64(&pieceZeroWrites); got != 1 {
		t.Fatalf("piece-0 write batches = %d, want exactly 1 (interleaved writes detected)", got)
	}

	firstMI, err := metainfo.Load(bytes.NewReader(results[0].body))
	if err != nil {
		t.Fatal(err)
	}
	e.assertReadBackConsistent(t, ih, files, firstMI.InfoBytes)
}

// TestUploadSessionWaiterCancelDoesNotAffectLeader covers interaction I2: a
// coalesced waiter disconnects while the leader is still writing; the leader
// completes and publishes a consistent batch.
func TestUploadSessionWaiterCancelDoesNotAffectLeader(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "waiter.bin", content: deterministicContent(10, 256*1024)}}
	name := "waiter-cancel-root"
	ih := expectedUploadInfohash(t, name, files)

	var leaders, waiterJoins int64
	entered := make(chan struct{})
	release := make(chan struct{})
	waiterJoined := make(chan struct{}, 1)
	var enteredOnce sync.Once
	e.installHooks(UploadHookSet{
		SessionStarted: func(metainfo.Hash) { atomic.AddInt64(&leaders, 1) },
		WaiterJoined: func(metainfo.Hash) {
			atomic.AddInt64(&waiterJoins, 1)
			select {
			case waiterJoined <- struct{}{}:
			default:
			}
		},
		BeforePieceWrite: func(_ context.Context, pieceIndex int) error {
			if pieceIndex == 0 {
				enteredOnce.Do(func() { close(entered) })
				<-release
			}
			return nil
		},
	})

	leaderCh := runUploadAsync(e, context.Background(), name, files)
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("waiter-cancel test: leader never started")
	}

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(e.uploadRequest(e.t, waiterCtx, name, files))
		if resp != nil {
			_ = resp.Body.Close()
		}
		waiterErr <- err
	}()
	select {
	case <-waiterJoined:
	case <-time.After(15 * time.Second):
		t.Fatal("waiter did not join")
	}

	cancelWaiter()
	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter cancel error = %v, want context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("canceled waiter did not return")
	}

	close(release)
	select {
	case res := <-leaderCh:
		if res.err != nil {
			t.Fatalf("leader transport error after waiter cancel: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("leader status %d: %s", res.status, res.body)
		}
		mi, err := metainfo.Load(bytes.NewReader(res.body))
		if err != nil {
			t.Fatal(err)
		}
		e.assertReadBackConsistent(t, ih, files, mi.InfoBytes)
	case <-time.After(30 * time.Second):
		t.Fatal("leader did not complete after waiter cancellation")
	}

	if got := atomic.LoadInt64(&leaders); got != 1 {
		t.Fatalf("leaders = %d, want 1", got)
	}
	if got := atomic.LoadInt64(&waiterJoins); got != 1 {
		t.Fatalf("waiter joins = %d, want 1", got)
	}
}

// TestUploadSessionPublishFailureCleanupAndRetry injects a fault while copying
// the staged batch into canonical storage. The partial canonical batch and the
// staging area are removed, and a retry succeeds.
func TestUploadSessionPublishFailureCleanupAndRetry(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "publish.bin", content: deterministicContent(21, 400*1024)}}
	name := "publish-fail-root"
	ih := expectedUploadInfohash(t, name, files)

	stageDirCh := make(chan string, 1)
	var faultOnce atomic.Bool
	e.installHooks(UploadHookSet{
		StageDirectory: func(_ metainfo.Hash, dir string) {
			select {
			case stageDirCh <- dir:
			default:
			}
		},
		BeforePublishPiece: func(_ context.Context, pieceIndex int) error {
			if pieceIndex == 1 && faultOnce.CompareAndSwap(false, true) {
				return errors.New("injected publish failure")
			}
			return nil
		},
	})

	resp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("upload request: %v", err)
	}
	body := readAllBody(t, resp)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("publish-failing upload status %d, want 500; body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "injected publish failure") {
		t.Fatalf("error body should contain the publish fault: %s", body)
	}

	var stageDir string
	select {
	case stageDir = <-stageDirCh:
	case <-time.After(10 * time.Second):
		t.Fatal("stage hook never fired")
	}
	eventually(t, 5*time.Second, 20*time.Millisecond, func() bool {
		_, err := os.Stat(stageDir)
		return os.IsNotExist(err)
	})
	e.waitSessionGone(ih)

	if _, err := os.Stat(filepath.Join(e.dataDir, ih.HexString())); !os.IsNotExist(err) {
		t.Fatal("partial canonical piece directory must be removed after publish failure")
	}
	if _, err := os.Stat(filepath.Join(e.metaDir, ih.HexString()+".torrent")); !os.IsNotExist(err) {
		t.Fatal("no metainfo should be published after a publish failure")
	}

	retryResp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("retry transport error: %v", err)
	}
	retryBody := readAllBody(t, retryResp)
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retry status %d: %s", retryResp.StatusCode, retryBody)
	}
	retryMI, err := metainfo.Load(bytes.NewReader(retryBody))
	if err != nil {
		t.Fatal(err)
	}
	e.assertReadBackConsistent(t, ih, files, retryMI.InfoBytes)
}

// dirMetaStorage is a tiny file-backed MetainfoStorage used by the
// metainfo-save failure test.
type dirMetaStorage struct {
	dir string
}

func (s *dirMetaStorage) path(ih metainfo.Hash) string {
	return filepath.Join(s.dir, ih.HexString()+".torrent")
}

func (s *dirMetaStorage) Put(ih metainfo.Hash, data []byte) error {
	return os.WriteFile(s.path(ih), data, 0o660)
}

func (s *dirMetaStorage) Get(ih metainfo.Hash) (io.ReadCloser, error) {
	f, err := os.Open(s.path(ih))
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (s *dirMetaStorage) Delete(ih metainfo.Hash) error {
	if err := os.Remove(s.path(ih)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// flakyMetaStorage fails the first Put and delegates afterwards.
type flakyMetaStorage struct {
	inner       *dirMetaStorage
	failPutOnce atomic.Bool
	putCalls    atomic.Int32
}

func (s *flakyMetaStorage) Put(ih metainfo.Hash, data []byte) error {
	s.putCalls.Add(1)
	if s.failPutOnce.CompareAndSwap(false, true) {
		return errors.New("injected metainfo write failure")
	}
	return s.inner.Put(ih, data)
}

func (s *flakyMetaStorage) Get(ih metainfo.Hash) (io.ReadCloser, error) {
	return s.inner.Get(ih)
}

func (s *flakyMetaStorage) Delete(ih metainfo.Hash) error {
	return s.inner.Delete(ih)
}

// TestUploadSessionMetainfoSaveFailureCleansAndRetries covers the last commit
// step failing after pieces are canonical: cleanup removes the canonical batch
// and metainfo, and a retry succeeds through the interface storage backend.
func TestUploadSessionMetainfoSaveFailureCleansAndRetries(t *testing.T) {
	root := t.TempDir()
	metaDir := filepath.Join(root, "meta-iface")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metaStore := &flakyMetaStorage{inner: &dirMetaStorage{dir: metaDir}}
	e := newUploadTestEnvWithMetaStorage(t, metaStore)

	files := []uploadTestFile{{filename: "meta.bin", content: deterministicContent(31, 128*1024)}}
	name := "meta-save-root"
	ih := expectedUploadInfohash(t, name, files)

	resp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	body := readAllBody(t, resp)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("metainfo-save failure upload status %d, want 500; body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "injected metainfo write failure") {
		t.Fatalf("error body should mention metainfo failure: %s", body)
	}
	e.waitSessionGone(ih)
	if _, err := os.Stat(filepath.Join(e.dataDir, ih.HexString())); !os.IsNotExist(err) {
		t.Fatal("canonical pieces must be removed when metainfo commit fails")
	}
	if _, err := os.Stat(filepath.Join(metaDir, ih.HexString()+".torrent")); !os.IsNotExist(err) {
		t.Fatal("no metainfo file may remain after a failed commit")
	}

	retryResp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), name, files))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	retryBody := readAllBody(t, retryResp)
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("retry status %d: %s", retryResp.StatusCode, retryBody)
	}
	retryMI, err := metainfo.Load(bytes.NewReader(retryBody))
	if err != nil {
		t.Fatal(err)
	}
	e.assertReadBackConsistent(t, ih, files, retryMI.InfoBytes)
}

// TestUploadValidationErrors checks malformed upload requests are rejected
// before any session or storage is touched.
func TestUploadValidationErrors(t *testing.T) {
	e := newUploadTestEnv(t)
	files := []uploadTestFile{{filename: "ok.txt", content: []byte("hello")}}

	// Missing name field.
	body, ct := buildUploadMultipart(t, "", files)
	resp, err := http.Post(e.srv.URL+"/upload", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing name: status %d, want 400", resp.StatusCode)
	}
	readAllBody(t, resp)

	// Missing files field.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("name", "no-files"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Post(e.srv.URL+"/upload", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing files: status %d, want 400", resp.StatusCode)
	}
	readAllBody(t, resp)

	// Unsafe path component.
	bad := []uploadTestFile{{filename: "../escape.txt", content: []byte("x")}}
	body, ct = buildUploadMultipart(t, "bad-path", bad)
	resp, err = http.Post(e.srv.URL+"/upload", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsafe path: status %d, want 400", resp.StatusCode)
	}
	readAllBody(t, resp)
}

// TestCopyContextAwareCancellation covers the context-aware copy helper used
// by both the hashing and piece-writing feeds.
func TestCopyContextAwareCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := copyContextAware(ctx, io.Discard, strings.NewReader("data"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy error = %v, want context.Canceled", err)
	}

	var out bytes.Buffer
	if err := copyContextAware(context.Background(), &out, strings.NewReader("payload")); err != nil {
		t.Fatalf("active copy: %v", err)
	}
	if out.String() != "payload" {
		t.Fatalf("copied %q, want payload", out.String())
	}
}

// TestDeleteMetaInfoBackends exercises metainfo deletion for the plain
// directory backend and a custom MetainfoStorage implementing Delete.
func TestDeleteMetaInfoBackends(t *testing.T) {
	dir := t.TempDir()
	ih := metainfo.Hash{0x0a, 0x0b}
	key := filepath.Join(dir, ih.HexString()+".torrent")
	if err := os.WriteFile(key, []byte("dummy"), 0o660); err != nil {
		t.Fatal(err)
	}
	h := &Handler{}
	dirPtr := dir
	h.MetainfoCacheDir = &dirPtr
	if err := h.deleteMetaInfo(ih); err != nil {
		t.Fatalf("deleteMetaInfo dir backend: %v", err)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatalf("metainfo file still exists: %v", err)
	}

	store := &dirMetaStorage{dir: t.TempDir()}
	if err := store.Put(ih, []byte("dummy")); err != nil {
		t.Fatal(err)
	}
	h2 := &Handler{MetainfoStorageInterface: store}
	if err := h2.deleteMetaInfo(ih); err != nil {
		t.Fatalf("deleteMetaInfo interface backend: %v", err)
	}
	if _, err := os.Stat(store.path(ih)); !os.IsNotExist(err) {
		t.Fatal("interface backend metainfo was not deleted")
	}
}

// TestUploadManagerStateMachine exercises coalescing, retention of committed
// sessions and re-leadership after removal.
func TestUploadManagerStateMachine(t *testing.T) {
	m := NewUploadManager()
	ih := metainfo.Hash{0x01, 0x02}

	s1, leader := m.Acquire(ih)
	if !leader {
		t.Fatal("first Acquire must be the leader")
	}
	s2, leader := m.Acquire(ih)
	if leader || s2 != s1 {
		t.Fatal("second Acquire must return the existing session as a waiter")
	}
	if m.Get(ih) != s1 {
		t.Fatal("Get should return the registered session")
	}

	committed := metainfo.MetaInfo{CreatedBy: "test"}
	s1.commit(committed)
	select {
	case <-s1.Done():
	case <-time.After(time.Second):
		t.Fatal("Done not closed after commit")
	}
	if !s1.Committed() || s1.MetaInfo().CreatedBy != "test" {
		t.Fatal("session should be committed with its metainfo")
	}

	// Committed sessions are retained: a later upload replays the result.
	s3, leader := m.Acquire(ih)
	if leader || s3 != s1 {
		t.Fatal("Acquire after commit must join the retained committed session")
	}
	if h := (&Handler{Uploads: m}).uploadReadBlocked(ih); h {
		t.Fatal("committed session must not block reads")
	}

	// Failed sessions are removed so retries can lead.
	failedIH := metainfo.Hash{0x03}
	s4 := newUploadSession(failedIH)
	m.sessions[failedIH] = s4
	s4.fail(errors.New("boom"))
	m.Remove(failedIH, s4)
	if m.Get(failedIH) != nil {
		t.Fatal("Remove should drop the failed session")
	}
	s5, leader := m.Acquire(failedIH)
	if !leader || s5 == s4 {
		t.Fatal("Acquire after Remove must create a fresh leader session")
	}

	// Remove ignores a different session instance for the same hash.
	other := newUploadSession(ih)
	m.Remove(ih, other)
	if m.Get(ih) != s1 {
		t.Fatal("Remove must not delete a session that is not the registered one")
	}
}

// TestUploadManagerConcurrentAcquire asserts exactly one leader wins under
// parallel arbitration for the same hash.
func TestUploadManagerConcurrentAcquire(t *testing.T) {
	m := NewUploadManager()
	ih := metainfo.Hash{0x04}
	var leaders, waiters int64
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, leader := m.Acquire(ih)
			if leader {
				atomic.AddInt64(&leaders, 1)
			} else {
				atomic.AddInt64(&waiters, 1)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt64(&leaders); got != 1 {
		t.Fatalf("leaders = %d, want 1", got)
	}
	if got := atomic.LoadInt64(&waiters); got != 31 {
		t.Fatalf("waiters = %d, want 31", got)
	}
}

// TestReadRoutesBaselineBehavior covers A6 for routes not exercised by the
// upload flow: unknown-hash nowait semantics, /fileState missing file and
// POST /metainfo followed by /info.
func TestReadRoutesBaselineBehavior(t *testing.T) {
	e := newUploadTestEnv(t)

	unknownIH := strings.Repeat("ab", 20)
	resp := httpGetOK(t, e.urlFor("/info", url.Values{"ih": {unknownIH}, "nowait": {"1"}}))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("unknown /info nowait status %d, want 202", resp.StatusCode)
	}
	body := readAllBody(t, resp)
	if !strings.Contains(string(body), "info not ready") {
		t.Fatalf("unexpected not-ready body: %s", body)
	}

	files := []uploadTestFile{{filename: "keep.txt", content: deterministicContent(11, 4096)}}
	ih := expectedUploadInfohash(t, "baseline-root", files)
	upResp, err := http.DefaultClient.Do(e.uploadRequest(t, context.Background(), "baseline-root", files))
	if err != nil {
		t.Fatal(err)
	}
	upBody := readAllBody(t, upResp)
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("setup upload status %d: %s", upResp.StatusCode, upBody)
	}
	fsMissing := httpGetOK(t, e.urlFor("/fileState", url.Values{"ih": {ih.HexString()}, "path": {"does-not-exist.txt"}}))
	if fsMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("/fileState missing path status %d, want 404", fsMissing.StatusCode)
	}
	readAllBody(t, fsMissing)

	// POST /metainfo (bencoded MetaInfo body) still registers info and the
	// subsequent GET /info returns its InfoBytes unchanged.
	postContent := deterministicContent(12, 8192)
	postInfo := &metainfo.Info{
		Name:        "post-metainfo.bin",
		Length:      int64(len(postContent)),
		PieceLength: metainfo.ChoosePieceLength(int64(len(postContent))),
	}
	postPieces, err := metainfo.GeneratePieces(bytes.NewReader(postContent), postInfo.PieceLength, nil)
	if err != nil {
		t.Fatal(err)
	}
	postInfo.Pieces = postPieces
	postMI := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(postInfo)}
	var postBuf bytes.Buffer
	if err := postMI.Write(&postBuf); err != nil {
		t.Fatal(err)
	}
	postResp, err := http.Post(e.srv.URL+"/metainfo", "application/x-bittorrent", &postBuf)
	if err != nil {
		t.Fatalf("POST /metainfo: %v", err)
	}
	postBody := readAllBody(t, postResp)
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /metainfo status %d: %s", postResp.StatusCode, postBody)
	}
	if strings.TrimSpace(string(postBody)) != postMI.HashInfoBytes().HexString() {
		t.Fatalf("POST /metainfo response %q does not match hash %s", postBody, postMI.HashInfoBytes())
	}
	infoResp := httpGetOK(t, e.urlFor("/info", url.Values{"ih": {postMI.HashInfoBytes().HexString()}}))
	if infoResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /info after POST /metainfo status %d", infoResp.StatusCode)
	}
	infoBytes := readAllBody(t, infoResp)
	if !bytes.Equal(infoBytes, postMI.InfoBytes) {
		t.Fatal("/info after POST /metainfo returned different InfoBytes")
	}

	// GET /metainfo for the POSTed hash serves a decodable .torrent with the
	// same info bytes.
	miResp := httpGetOK(t, e.urlFor("/metainfo", url.Values{"ih": {postMI.HashInfoBytes().HexString()}}))
	if miResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metainfo after POST status %d", miResp.StatusCode)
	}
	gotMI, err := metainfo.Load(bytes.NewReader(readAllBody(t, miResp)))
	if err != nil {
		t.Fatalf("decode GET /metainfo: %v", err)
	}
	if !bytes.Equal(gotMI.InfoBytes, postMI.InfoBytes) {
		t.Fatal("GET /metainfo after POST changed InfoBytes")
	}
}
