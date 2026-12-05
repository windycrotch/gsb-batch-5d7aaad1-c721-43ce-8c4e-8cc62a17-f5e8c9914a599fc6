/*
Copyright 2022-2025 The nagare media authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package genericserve_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/nagare-media/ingest/pkg/app/genericserve"
	"github.com/nagare-media/ingest/pkg/config/v1alpha1"
	"github.com/nagare-media/ingest/pkg/http/router"
	"github.com/nagare-media/ingest/pkg/volume"
	"github.com/nagare-media/ingest/pkg/volume/fs"
	"github.com/nagare-media/ingest/pkg/volume/mem"
)

// ---------------------------------------------------------------------------
// test doubles
// ---------------------------------------------------------------------------

type testRegistry struct {
	volumes map[string]volume.Volume
}

func (r *testRegistry) Get(name string) (volume.Volume, bool) {
	v, ok := r.volumes[name]
	return v, ok
}

type testExecCtx struct {
	log      *zap.SugaredLogger
	registry volume.Registry
	prefix   string
}

func (e *testExecCtx) Logger() *zap.SugaredLogger      { return e.log }
func (e *testExecCtx) PathPrefix(...string) string     { return e.prefix }
func (e *testExecCtx) VolumeRegistry() volume.Registry { return e.registry }

// failAfterReader wraps a FileReader and starts returning an error after
// exactly failAfter bytes have been delivered, simulating a file that is
// deleted or replaced while the response body is being streamed. Each read is
// capped so the failure is reached mid-transfer even when the underlying
// reader hands out large blocks.
type failAfterReader struct {
	volume.FileReader
	delivered int64
	failAfter int64
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.delivered >= r.failAfter {
		return 0, os.ErrNotExist
	}
	remaining := r.failAfter - r.delivered
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.FileReader.Read(p)
	r.delivered += int64(n)
	if r.delivered >= r.failAfter {
		// the allowed prefix has been delivered; the next read fails
		return n, nil
	}
	return n, err
}

// failStatFileReader wraps a FileReader that also implements Stat: Stat reports
// os.ErrNotExist, simulating a file deleted after open but before headers are
// sent.
type failStatFileReader struct {
	volume.FileReader
}

func (r *failStatFileReader) Stat() (os.FileInfo, error) {
	return nil, os.ErrNotExist
}

type failingVolume struct {
	volume.Volume
	failOnStat bool
}

func (v *failingVolume) Open(name string) (volume.File, error) {
	f, err := v.Volume.Open(name)
	if err != nil {
		return nil, err
	}
	return &failingFile{File: f, failOnStat: v.failOnStat}, nil
}

// gatingVolume produces readers whose first Read blocks until gate is closed,
// after signalling started. It makes "modify the file while the body is being
// sent" scenarios deterministic: the test waits for the transfer to reach its
// first body read, changes the file, then releases the read.
type gatingVolume struct {
	volume.Volume
	started chan struct{}
	gate    <-chan struct{}
	once    sync.Once
}

func (v *gatingVolume) signalStarted() {
	v.once.Do(func() { close(v.started) })
}

func (v *gatingVolume) Open(name string) (volume.File, error) {
	f, err := v.Volume.Open(name)
	if err != nil {
		return nil, err
	}
	return &gatingFile{File: f, vol: v}, nil
}

type gatingFile struct {
	volume.File
	vol *gatingVolume
}

func (f *gatingFile) AcquireReader() (volume.FileReader, error) {
	fr, err := f.File.AcquireReader()
	if err != nil {
		return nil, err
	}
	return &gatingFileReader{FileReader: fr, vol: f.vol}, nil
}

type gatingFileReader struct {
	volume.FileReader
	vol       *gatingVolume
	gateTaken bool
}

func (r *gatingFileReader) Read(p []byte) (int, error) {
	if !r.gateTaken {
		r.gateTaken = true
		r.vol.signalStarted()
		<-r.vol.gate
	}
	return r.FileReader.Read(p)
}

type failingFile struct {
	volume.File
	failOnStat bool
}

func (f *failingFile) AcquireReader() (volume.FileReader, error) {
	fr, err := f.File.AcquireReader()
	if err != nil {
		return nil, err
	}
	if f.failOnStat {
		return &failStatFileReader{FileReader: fr}, nil
	}
	return fr, nil
}

// ---------------------------------------------------------------------------
// test harness
// ---------------------------------------------------------------------------

type testServer struct {
	app     *fiber.App
	ln      net.Listener
	baseURL string
	rootDir string // empty for mem-only servers
	volume  volume.Volume
	client  *http.Client
}

func newMemTestServer(t *testing.T) *testServer {
	t.Helper()
	return newTestServer(t, nil, "")
}

func newFSTestServer(t *testing.T) *testServer {
	t.Helper()
	rootDir := t.TempDir()
	vol, err := fs.New(v1alpha1.Volume{
		Name:       "test",
		FileSystem: &v1alpha1.FileSystemVolume{Path: rootDir},
	})
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	return newTestServer(t, vol, rootDir)
}

func newTestServer(t *testing.T, vol volume.Volume, rootDir string) *testServer {
	t.Helper()

	if vol == nil {
		var err error
		vol, err = mem.New(v1alpha1.Volume{
			Name:   "test",
			Memory: &v1alpha1.MemoryVolume{},
		})
		if err != nil {
			t.Fatalf("mem.New: %v", err)
		}
	}

	log := zap.NewNop().Sugar()
	registry := &testRegistry{volumes: map[string]volume.Volume{"test": vol}}
	execCtx := &testExecCtx{log: log, registry: registry, prefix: "/srv/app"}

	cfg := v1alpha1.App{
		Name: "app",
		HTTP: &v1alpha1.HTTPApp{
			Host: "**",
			Path: "/",
		},
		GenericServe: &v1alpha1.GenericServe{
			AppRef:      v1alpha1.Reference{Name: "app"},
			VolumesRefs: []v1alpha1.Reference{{Name: "test"}},
		},
	}

	a, err := genericserve.New(cfg)
	if err != nil {
		t.Fatalf("genericserve.New: %v", err)
	}
	a.SetExecCtx(execCtx)
	a.SetCtx(context.Background())

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	rtr := router.New(app)
	reg, ok := a.(interface {
		RegisterHTTPRoutes(router.Router, bool) error
	})
	if !ok {
		t.Fatal("app does not implement RegisterHTTPRoutes")
	}
	if err := reg.RegisterHTTPRoutes(rtr, false); err != nil {
		t.Fatalf("RegisterHTTPRoutes: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- app.Listener(ln) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		select {
		case <-serveErr:
		case <-time.After(2 * time.Second):
		}
		_ = ln.Close()
	})

	// dedicated client per server; disable keep-alive so every connection is
	// released with its response and server shutdown does not wait on idle
	// sockets
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &testServer{
		app:     app,
		ln:      ln,
		baseURL: "http://" + ln.Addr().String(),
		rootDir: rootDir,
		volume:  vol,
		client:  client,
	}
}

// volumePath maps an HTTP request path to the path used inside the volume.
// ExecCtx.PathPrefix is "/srv/app" and no Host segment is added for the
// "example.com" Host used by the tests (hostname appended to the prefix).
func (s *testServer) volumePath(httpPath string) string {
	return "/srv/app/example.com" + httpPath
}

func (s *testServer) writeFile(t *testing.T, httpPath string, content []byte) {
	t.Helper()
	volPath := s.volumePath(httpPath)
	if s.rootDir != "" {
		abs := filepath.Join(s.rootDir, filepath.FromSlash(volPath))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(abs, content, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return
	}

	f, err := s.volume.OpenCreate(volPath)
	if err != nil {
		t.Fatalf("OpenCreate: %v", err)
	}
	w, err := f.AcquireWriter(false)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func (s *testServer) modTime(t *testing.T, httpPath string) time.Time {
	t.Helper()
	if s.rootDir != "" {
		abs := filepath.Join(s.rootDir, filepath.FromSlash(s.volumePath(httpPath)))
		info, err := os.Stat(abs)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		return info.ModTime()
	}
	f, err := s.volume.Open(s.volumePath(httpPath))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	fr, err := f.AcquireReader()
	if err != nil {
		t.Fatalf("AcquireReader: %v", err)
	}
	defer func() { _ = fr.Close() }()
	return fr.ModTime()
}

func (s *testServer) do(t *testing.T, method, httpPath string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, s.baseURL+httpPath, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = "example.com"
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		// return the response together with the read error through t-safe means
		return resp, []byte(fmt.Sprintf("__READ_ERROR__:%v", readErr))
	}
	if closeErr != nil {
		t.Fatalf("response body close: %v", closeErr)
	}
	return resp, body
}

// ---------------------------------------------------------------------------
// tests: ordinary requests
// ---------------------------------------------------------------------------

func TestGet_SimpleOK(t *testing.T) {
	for _, srv := range []*testServer{newMemTestServer(t), newFSTestServer(t)} {
		content := []byte("hello world this is a segment")
		srv.writeFile(t, "/segment.m4s", content)

		resp, body := srv.do(t, http.MethodGet, "/segment.m4s", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		if string(body) != string(content) {
			t.Fatalf("body mismatch: got %q want %q", body, content)
		}
		if resp.Header.Get("ETag") == "" {
			t.Fatal("expected ETag header")
		}
		if resp.Header.Get("Last-Modified") == "" {
			t.Fatal("expected Last-Modified header")
		}
		if resp.Header.Get("Accept-Ranges") != "bytes" {
			t.Fatalf("expected Accept-Ranges: bytes, got %q", resp.Header.Get("Accept-Ranges"))
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("expected nosniff, got %q", resp.Header.Get("X-Content-Type-Options"))
		}
		if resp.ContentLength != int64(len(content)) {
			t.Fatalf("expected Content-Length %d, got %d", len(content), resp.ContentLength)
		}
	}
}

func TestGet_NotFound(t *testing.T) {
	srv := newMemTestServer(t)
	resp, _ := srv.do(t, http.MethodGet, "/missing.m4s", nil)
	if resp == nil {
		t.Fatal("expected a response")
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

func TestGet_ETagDescribesReturnedContent(t *testing.T) {
	srv := newFSTestServer(t)
	content := []byte("validator check content")
	srv.writeFile(t, "/f.m4s", content)
	mt := srv.modTime(t, "/f.m4s")
	wantETag := fmt.Sprintf("\"%x-%x\"", mt.UnixMilli(), len(content))

	resp, body := srv.do(t, http.MethodGet, "/f.m4s", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("ETag"); got != wantETag {
		t.Fatalf("ETag mismatch: got %q want %q", got, wantETag)
	}
	if string(body) != string(content) {
		t.Fatalf("body mismatch")
	}
}

// ---------------------------------------------------------------------------
// tests: conditional requests
// ---------------------------------------------------------------------------

func TestGet_IfNoneMatch_Hit(t *testing.T) {
	srv := newFSTestServer(t)
	content := []byte("cached content body")
	srv.writeFile(t, "/c.m4s", content)
	etag := srv.currentETag(t, "/c.m4s")

	resp, body := srv.do(t, http.MethodGet, "/c.m4s", map[string]string{
		"If-None-Match": etag,
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("304 must not carry a body, got %q", body)
	}
	if resp.Header.Get("ETag") != etag {
		t.Fatalf("304 must carry current ETag, got %q want %q", resp.Header.Get("ETag"), etag)
	}
	if resp.Header.Get("Last-Modified") == "" {
		t.Fatal("304 must carry Last-Modified")
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatalf("304 must not carry Content-Length, got %q", resp.Header.Get("Content-Length"))
	}
	if resp.Header.Get("Content-Range") != "" {
		t.Fatalf("304 must not carry Content-Range, got %q", resp.Header.Get("Content-Range"))
	}
}

func TestGet_IfNoneMatch_Miss(t *testing.T) {
	srv := newMemTestServer(t)
	srv.writeFile(t, "/c.m4s", []byte("fresh content"))

	resp, body := srv.do(t, http.MethodGet, "/c.m4s", map[string]string{
		"If-None-Match": `"deadbeef-0"`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on stale validator, got %d", resp.StatusCode)
	}
	if string(body) != "fresh content" {
		t.Fatalf("expected full body, got %q", body)
	}
}

func TestGet_IfNoneMatch_Wildcard(t *testing.T) {
	srv := newMemTestServer(t)
	srv.writeFile(t, "/c.m4s", []byte("x"))
	resp, body := srv.do(t, http.MethodGet, "/c.m4s", map[string]string{
		"If-None-Match": "*",
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 for *, got %d", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatal("304 must not carry a body")
	}
}

func TestGet_IfModifiedSince_Hit(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/m.m4s", []byte("manifest"))
	mt := srv.modTime(t, "/m.m4s")

	// request with a timestamp in the future => not modified
	resp, body := srv.do(t, http.MethodGet, "/m.m4s", map[string]string{
		"If-Modified-Since": mt.Add(time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatal("304 must not carry a body")
	}
}

func TestGet_IfModifiedSince_Miss(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/m.m4s", []byte("manifest"))
	mt := srv.modTime(t, "/m.m4s")

	// request with a timestamp in the past => modified, full response
	resp, body := srv.do(t, http.MethodGet, "/m.m4s", map[string]string{
		"If-Modified-Since": mt.Add(-time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if string(body) != "manifest" {
		t.Fatalf("expected full body, got %q", body)
	}
}

func TestGet_IfNoneMatch_TakesPrecedenceOverIfModifiedSince(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/p.m4s", []byte("precedence"))
	mt := srv.modTime(t, "/p.m4s")
	etag := srv.currentETag(t, "/p.m4s")

	// If-None-Match matches (=>304) even though If-Modified-Since would miss
	resp, body := srv.do(t, http.MethodGet, "/p.m4s", map[string]string{
		"If-None-Match":     etag,
		"If-Modified-Since": mt.Add(-time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 due to If-None-Match precedence, got %d", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatal("304 must not carry a body")
	}

	// If-None-Match misses => 200 even though If-Modified-Since would hit
	resp, body = srv.do(t, http.MethodGet, "/p.m4s", map[string]string{
		"If-None-Match":     `"other-1"`,
		"If-Modified-Since": mt.Add(time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when If-None-Match misses, got %d", resp.StatusCode)
	}
	if string(body) != "precedence" {
		t.Fatalf("expected full body, got %q", body)
	}
}

func TestGet_IfMatch(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/im.m4s", []byte("if-match body"))
	etag := srv.currentETag(t, "/im.m4s")

	// matching If-Match => normal 200
	resp, body := srv.do(t, http.MethodGet, "/im.m4s", map[string]string{
		"If-Match": etag,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for matching If-Match, got %d", resp.StatusCode)
	}
	if string(body) != "if-match body" {
		t.Fatalf("body mismatch: %q", body)
	}

	// non-matching If-Match => 412
	resp, _ = srv.do(t, http.MethodGet, "/im.m4s", map[string]string{
		"If-Match": `"nope-9"`,
	})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("expected 412, got %d", resp.StatusCode)
	}
	if resp.Header.Get("ETag") != etag {
		t.Fatalf("412 must carry current ETag, got %q", resp.Header.Get("ETag"))
	}

	// wildcard matches an existing representation
	resp, _ = srv.do(t, http.MethodGet, "/im.m4s", map[string]string{
		"If-Match": "*",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for If-Match: *, got %d", resp.StatusCode)
	}
}

func TestGet_IfUnmodifiedSince(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/u.m4s", []byte("unmodified"))
	mt := srv.modTime(t, "/u.m4s")

	// resource unmodified since a future timestamp => 200
	resp, body := srv.do(t, http.MethodGet, "/u.m4s", map[string]string{
		"If-Unmodified-Since": mt.Add(time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if string(body) != "unmodified" {
		t.Fatalf("body mismatch: %q", body)
	}

	// resource modified after an old timestamp => 412
	resp, _ = srv.do(t, http.MethodGet, "/u.m4s", map[string]string{
		"If-Unmodified-Since": mt.Add(-time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("expected 412, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// tests: Range and conditional combinations
// ---------------------------------------------------------------------------

func TestGet_Range_PartialContent(t *testing.T) {
	for _, srv := range []*testServer{newMemTestServer(t), newFSTestServer(t)} {
		content := []byte("0123456789abcdef") // 16 bytes
		srv.writeFile(t, "/r.m4s", content)

		resp, body := srv.do(t, http.MethodGet, "/r.m4s", map[string]string{
			"Range": "bytes=2-5",
		})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("expected 206, got %d", resp.StatusCode)
		}
		if string(body) != "2345" {
			t.Fatalf("expected bytes 2-5, got %q", body)
		}
		if got := resp.Header.Get("Content-Range"); got != "bytes 2-5/16" {
			t.Fatalf("unexpected Content-Range: %q", got)
		}
		if resp.ContentLength != 4 {
			t.Fatalf("expected Content-Length 4, got %d", resp.ContentLength)
		}
		// ETag still describes the full representation
		if resp.Header.Get("ETag") == "" {
			t.Fatal("206 must carry the full representation ETag")
		}
	}
}

func TestGet_Range_Suffix(t *testing.T) {
	srv := newMemTestServer(t)
	content := []byte("0123456789")
	srv.writeFile(t, "/s.m4s", content)

	resp, body := srv.do(t, http.MethodGet, "/s.m4s", map[string]string{
		"Range": "bytes=-4",
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", resp.StatusCode)
	}
	if string(body) != "6789" {
		t.Fatalf("expected last 4 bytes, got %q", body)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 6-9/10" {
		t.Fatalf("unexpected Content-Range: %q", got)
	}
}

func TestGet_Range_Unsatisfiable(t *testing.T) {
	srv := newMemTestServer(t)
	srv.writeFile(t, "/r.m4s", []byte("short"))
	resp, _ := srv.do(t, http.MethodGet, "/r.m4s", map[string]string{
		"Range": "bytes=100-200",
	})
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416, got %d", resp.StatusCode)
	}
}

func TestGet_Range_WithIfNoneMatch_Hit(t *testing.T) {
	srv := newFSTestServer(t)
	srv.writeFile(t, "/rc.m4s", []byte("range conditional"))
	etag := srv.currentETag(t, "/rc.m4s")

	// Range + matching If-None-Match => 304, no body and no Content-Range
	resp, body := srv.do(t, http.MethodGet, "/rc.m4s", map[string]string{
		"Range":         "bytes=0-3",
		"If-None-Match": etag,
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("304 must not carry a body, got %q", body)
	}
	if resp.Header.Get("Content-Range") != "" {
		t.Fatalf("304 must not carry Content-Range, got %q", resp.Header.Get("Content-Range"))
	}
	if resp.Header.Get("ETag") != etag {
		t.Fatalf("304 must carry current ETag, got %q", resp.Header.Get("ETag"))
	}
}

func TestGet_Range_WithIfNoneMatch_Miss(t *testing.T) {
	srv := newMemTestServer(t)
	content := []byte("range conditional miss")
	srv.writeFile(t, "/rcm.m4s", content)

	// Range + non-matching If-None-Match => 206 with the requested range
	resp, body := srv.do(t, http.MethodGet, "/rcm.m4s", map[string]string{
		"Range":         "bytes=0-4",
		"If-None-Match": `"stale-0"`,
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", resp.StatusCode)
	}
	if string(body) != string(content[:5]) {
		t.Fatalf("expected first 5 bytes, got %q", body)
	}
}

func TestGet_IfRange_ETag(t *testing.T) {
	srv := newFSTestServer(t)
	content := []byte("if-range-etag-data")
	srv.writeFile(t, "/ir.m4s", content)
	etag := srv.currentETag(t, "/ir.m4s")

	// matching If-Range => honor the Range
	resp, body := srv.do(t, http.MethodGet, "/ir.m4s", map[string]string{
		"Range":    "bytes=0-3",
		"If-Range": etag,
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 when If-Range matches, got %d", resp.StatusCode)
	}
	if string(body) != string(content[:4]) {
		t.Fatalf("expected range body, got %q", body)
	}

	// non-matching If-Range => ignore Range, send full representation
	resp, body = srv.do(t, http.MethodGet, "/ir.m4s", map[string]string{
		"Range":    "bytes=0-3",
		"If-Range": `"other-1"`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when If-Range mismatches, got %d", resp.StatusCode)
	}
	if string(body) != string(content) {
		t.Fatalf("expected full body, got %q", body)
	}
	if resp.Header.Get("Content-Range") != "" {
		t.Fatalf("full response must not carry Content-Range, got %q", resp.Header.Get("Content-Range"))
	}
}

func TestGet_IfRange_Date(t *testing.T) {
	srv := newFSTestServer(t)
	content := []byte("if-range-date-data")
	srv.writeFile(t, "/ird.m4s", content)
	mt := srv.modTime(t, "/ird.m4s")

	// If-Range date in the future => representation unchanged, honor Range
	resp, body := srv.do(t, http.MethodGet, "/ird.m4s", map[string]string{
		"Range":    "bytes=0-2",
		"If-Range": mt.Add(time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", resp.StatusCode)
	}
	if string(body) != string(content[:3]) {
		t.Fatalf("expected range body, got %q", body)
	}

	// If-Range date in the past => representation changed, full 200
	resp, body = srv.do(t, http.MethodGet, "/ird.m4s", map[string]string{
		"Range":    "bytes=0-2",
		"If-Range": mt.Add(-time.Hour).UTC().Format(http.TimeFormat),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if string(body) != string(content) {
		t.Fatalf("expected full body, got %q", body)
	}
}

// ---------------------------------------------------------------------------
// tests: deletion / replacement while the file is being served
// ---------------------------------------------------------------------------

// failingMemVolume wraps the mem volume so readers can fail mid-stream.
type failingMemVolume struct {
	volume.Volume
	failAfter int64
}

func (v *failingMemVolume) Open(name string) (volume.File, error) {
	f, err := v.Volume.Open(name)
	if err != nil {
		return nil, err
	}
	return &failingMemFile{File: f, failAfter: v.failAfter}, nil
}

type failingMemFile struct {
	volume.File
	failAfter int64
}

func (f *failingMemFile) AcquireReader() (volume.FileReader, error) {
	fr, err := f.File.AcquireReader()
	if err != nil {
		return nil, err
	}
	return &failAfterReader{FileReader: fr, failAfter: f.failAfter}, nil
}

func TestGet_MidStreamFailure_IsRecognizable(t *testing.T) {
	// build a server backed by a volume whose readers fail after 1 KiB
	baseVol, err := mem.New(v1alpha1.Volume{Name: "test", Memory: &v1alpha1.MemoryVolume{}})
	if err != nil {
		t.Fatalf("mem.New: %v", err)
	}
	vol := &failingMemVolume{Volume: baseVol, failAfter: 1024}

	srv := newTestServer(t, vol, "")
	content := make([]byte, 8*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	srv.writeFile(t, "/big.m4s", content)

	resp, body := srv.do(t, http.MethodGet, "/big.m4s", nil)
	if resp == nil {
		t.Fatal("expected a response with headers")
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("headers were already flushed with 200, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(string(body), "__READ_ERROR__:") {
		t.Fatalf("expected a client-recognizable read failure, got %d bytes: %q", len(body), truncate(body))
	}
}

func TestGet_FSDeleteBeforeHeaders_Returns404(t *testing.T) {
	// volume that reports the file gone on the pre-header stat recheck
	rootDir := t.TempDir()
	baseVol, err := fs.New(v1alpha1.Volume{
		Name:       "test",
		FileSystem: &v1alpha1.FileSystemVolume{Path: rootDir},
	})
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}
	vol := &failingVolume{Volume: baseVol, failOnStat: true}
	srv := newTestServer(t, vol, rootDir)
	srv.writeFile(t, "/gone.m4s", []byte("will vanish"))

	resp, _ := srv.do(t, http.MethodGet, "/gone.m4s", nil)
	if resp == nil {
		t.Fatal("expected a response")
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected explicit non-2xx (404) before headers, got %d", resp.StatusCode)
	}
}

func TestGet_FSTruncateDuringTransfer_FailsRecognizably(t *testing.T) {
	rootDir := t.TempDir()
	baseVol, err := fs.New(v1alpha1.Volume{
		Name:       "test",
		FileSystem: &v1alpha1.FileSystemVolume{Path: rootDir},
	})
	if err != nil {
		t.Fatalf("fs.New: %v", err)
	}

	started := make(chan struct{})
	gate := make(chan struct{})
	vol := &gatingVolume{Volume: baseVol, started: started, gate: gate}
	srv := newTestServer(t, vol, rootDir)

	content := make([]byte, 4*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	srv.writeFile(t, "/trunc.m4s", content)
	volPath := filepath.Join(srv.rootDir, filepath.FromSlash(srv.volumePath("/trunc.m4s")))

	// drive the request in the background; it blocks on the first body Read
	type result struct {
		resp *http.Response
		body []byte
	}
	resCh := make(chan result, 1)
	go func() {
		resp, body := srv.do(t, http.MethodGet, "/trunc.m4s", nil)
		resCh <- result{resp: resp, body: body}
	}()

	// wait until the response reached its first body read, then truncate the
	// file and finally release the read
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer never reached the body read")
	}
	if err := os.Truncate(volPath, 64); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	close(gate)

	var res result
	select {
	case res = <-resCh:
	case <-time.After(10 * time.Second):
		t.Fatal("request did not finish")
	}
	if res.resp == nil {
		t.Fatal("expected response headers to already be committed")
	}
	// headers (200) were already flushed before the gated body read, so the
	// client must observe a recognizable incomplete transfer rather than a
	// complete success
	if res.resp.StatusCode != http.StatusOK {
		t.Fatalf("expected committed 200 headers, got %d", res.resp.StatusCode)
	}
	if len(res.body) == len(content) && !strings.HasPrefix(string(res.body), "__READ_ERROR__:") {
		t.Fatalf("transfer reported complete success despite truncation")
	}
	if !strings.HasPrefix(string(res.body), "__READ_ERROR__:") {
		t.Fatalf("expected a recognizable read failure, got %d bytes", len(res.body))
	}
}

// ---------------------------------------------------------------------------
// tests: concurrency
// ---------------------------------------------------------------------------

func TestGet_ConcurrentRequestsAndDeletion(t *testing.T) {
	srv := newFSTestServer(t)
	content := make([]byte, 16*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	srv.writeFile(t, "/live/segment.m4s", content)
	volPath := srv.volumePath("/live/segment.m4s")

	const n = 12
	var wg sync.WaitGroup
	results := make(chan string, n)

	// half the clients start before deletion, half after
	deleteOnce := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i >= n/2 {
				<-deleteOnce
			}
			resp, body := srv.do(t, http.MethodGet, "/live/segment.m4s", nil)
			if resp == nil {
				results <- "no-response"
				return
			}
			switch {
			case resp.StatusCode == http.StatusOK && string(body) == string(content):
				results <- "complete"
			case resp.StatusCode == http.StatusNotFound:
				results <- "not-found"
			case strings.HasPrefix(string(body), "__READ_ERROR__:"):
				// recognizable incomplete transfer
				if resp.StatusCode != http.StatusOK {
					results <- fmt.Sprintf("error-with-status-%d", resp.StatusCode)
					return
				}
				results <- "incomplete-recognized"
			default:
				results <- fmt.Sprintf("INVALID: status=%d bodyLen=%d contentLen=%d",
					resp.StatusCode, len(body), len(content))
			}
		}(i)
	}

	// cleanup task removes the file while requests are in flight
	go func() {
		time.Sleep(5 * time.Millisecond)
		_ = srv.volume.Delete(volPath)
		close(deleteOnce)
	}()

	wg.Wait()
	close(results)

	valid := map[string]bool{
		"complete":              true,
		"not-found":             true,
		"incomplete-recognized": true,
	}
	for r := range results {
		if !valid[r] {
			t.Fatalf("self-inconsistent request result: %s", r)
		}
	}
}

func TestGet_ConcurrentMidStreamFailures(t *testing.T) {
	baseVol, err := mem.New(v1alpha1.Volume{Name: "test", Memory: &v1alpha1.MemoryVolume{}})
	if err != nil {
		t.Fatalf("mem.New: %v", err)
	}
	vol := &failingMemVolume{Volume: baseVol, failAfter: 2048}
	srv := newTestServer(t, vol, "")

	content := make([]byte, 16*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	srv.writeFile(t, "/concurrent.m4s", content)

	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, body := srv.do(t, http.MethodGet, "/concurrent.m4s", nil)
			if resp == nil || resp.StatusCode != http.StatusOK {
				t.Errorf("expected 200 headers, got %+v", resp)
				return
			}
			if !strings.HasPrefix(string(body), "__READ_ERROR__:") {
				t.Errorf("expected recognizable incomplete transfer, got %d bytes", len(body))
			}
		}()
	}
	wg.Wait()
}

func TestGet_ConcurrentConditionalRequests(t *testing.T) {
	srv := newFSTestServer(t)
	content := []byte("stable segment body for cache tests")
	srv.writeFile(t, "/stable.m4s", content)
	etag := srv.currentETag(t, "/stable.m4s")

	const n = 10
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hdr := map[string]string{}
			if i%2 == 0 {
				hdr["If-None-Match"] = etag
			}
			resp, body := srv.do(t, http.MethodGet, "/stable.m4s", hdr)
			if i%2 == 0 {
				if resp.StatusCode != http.StatusNotModified || len(body) != 0 {
					t.Errorf("expected 304 no body, got %d body=%q", resp.StatusCode, body)
				}
			} else {
				if resp.StatusCode != http.StatusOK || string(body) != string(content) {
					t.Errorf("expected 200 full body, got %d", resp.StatusCode)
				}
			}
		}(i)
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (s *testServer) currentETag(t *testing.T, httpPath string) string {
	t.Helper()
	resp, _ := s.do(t, http.MethodGet, httpPath, nil)
	if resp == nil {
		t.Fatal("no response while fetching ETag")
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("empty ETag")
	}
	return etag
}

func truncate(b []byte) string {
	if len(b) > 40 {
		return string(b[:40]) + "..."
	}
	return string(b)
}
