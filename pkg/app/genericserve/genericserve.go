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

package genericserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/nagare-media/ingest/pkg/app"
	"github.com/nagare-media/ingest/pkg/config/v1alpha1"
	"github.com/nagare-media/ingest/pkg/event"
	"github.com/nagare-media/ingest/pkg/http"
	"github.com/nagare-media/ingest/pkg/http/router"
	"github.com/nagare-media/ingest/pkg/mime"
	"github.com/nagare-media/ingest/pkg/volume"
)

type genericServe struct {
	cfg         v1alpha1.App
	eventStream event.Stream
	ctx         context.Context
	execCtx     app.ExecCtx
}

var (
	DefaultConfig = v1alpha1.GenericServe{
		DefaultContentType: mime.ApplicationOctetStream,
		UseXAccelHeader:    false,
		UseXSendfileHeader: false,
	}
)

// stater is implemented by file readers that can restat the opened
// representation. The fs volume's reader implements it; it is used to detect a
// file that was deleted or replaced after it was opened but before response
// headers are sent.
type stater interface {
	Stat() (os.FileInfo, error)
}

func New(cfg v1alpha1.App) (app.App, error) {
	if err := app.CheckAndSetDefaults(&cfg); err != nil {
		return nil, err
	}
	if cfg.GenericServe.AppRef.Name == "" {
		return nil, errors.New("genericserve.New: appRef is missing")
	}
	if len(cfg.GenericServe.VolumesRefs) == 0 {
		return nil, errors.New("genericserve.New: volumesRef is missing")
	}
	for _, vr := range cfg.GenericServe.VolumesRefs {
		if vr.Name == "" {
			return nil, errors.New("genericserve.New: some volumesRef have no name")
		}
	}

	return &genericServe{
		cfg:         cfg,
		eventStream: event.NewStream(),
	}, nil
}

func (a *genericServe) Config() v1alpha1.App {
	return a.cfg
}

func (a *genericServe) HTTPConfig() *v1alpha1.HTTPApp {
	return a.cfg.HTTP
}

func (a *genericServe) EventStream() event.Stream {
	return a.eventStream
}

func (a *genericServe) SetCtx(ctx context.Context) {
	a.ctx = ctx
	a.eventStream.Start(ctx)
}

func (a *genericServe) SetExecCtx(execCtx app.ExecCtx) {
	a.execCtx = execCtx
}

func (a *genericServe) RegisterHTTPRoutes(router router.Router, handleOptions bool) error {
	router.Get("/+", a.handleGet)

	if handleOptions { // preflight requests
		router.Options("/+", http.NoContentHandler)
	}

	return nil
}

func (a *genericServe) handleGet(c *fiber.Ctx) error {
	log := a.execCtx.Logger()

	// determine file path
	httpPath := path.Join("/", c.Params("+")) // Join will also clean path
	prefixPath := path.Join(a.execCtx.PathPrefix(a.cfg.GenericServe.AppRef.Name), c.Hostname())
	prefixPath = http.PathIllegalCharsRegex.ReplaceAllString(prefixPath, http.PathIllegalReplaceStr)
	filePath := path.Join(prefixPath, httpPath)
	fileExt := path.Ext(filePath)

	for _, vRef := range a.cfg.GenericServe.VolumesRefs {
		vol, ok := a.execCtx.VolumeRegistry().Get(vRef.Name)
		if !ok {
			log.Errorf("volume named '%s' not found", vRef.Name)
			return fiber.ErrInternalServerError
		}

		file, err := vol.Open(filePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			log.With("error", err).Errorf("failed to open file '%s'", filePath)
			return fiber.ErrInternalServerError
		}

		fileReader, err := file.AcquireReader()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			log.With("error", err).Errorf("failed to acquire reader for file '%s'", filePath)
			return fiber.ErrInternalServerError
		}

		// found file; serve it
		return a.serveFile(c, file.Name(), fileReader, fileExt)
	}

	return fiber.ErrNotFound
}

func (a *genericServe) serveFile(c *fiber.Ctx, fileName string, fileReader volume.FileReader, fileExt string) error {
	// The reader must be closed exactly once. On every non-streamed exit path
	// (304, 412, 416, X-Accel, errors) this handler owns the close. When the
	// response is streamed, ownership is transferred to fasthttp: it reads the
	// body after the handler returns and closes the stream's io.Closer once
	// the transfer finishes. Closing here would tear down the descriptor before
	// any byte is sent.
	streamOwnedByTransport := false
	defer func() {
		if !streamOwnedByTransport {
			_ = fileReader.Close()
		}
	}()

	// representation validators: they always describe the complete file, even
	// when a Range is served
	lastModified := fileReader.ModTime()

	// Content-Length of the complete representation (-1 while still growing)
	var fullLength int
	select {
	case <-fileReader.WriteDone():
		s := fileReader.Size()
		// awkward overflow check for 32-bit systems
		// s. https://github.com/valyala/fasthttp/issues/1222
		fullLength = int(s)
		if s != int64(fullLength) {
			fullLength = -2
		}
	default:
		fullLength = -1
	}

	// ETag (strong validator derived from ModTime and complete length)
	var etag string
	if fullLength > 0 {
		etag = fmt.Sprintf("\"%x-%x\"", lastModified.UnixMilli(), fullLength)
	}

	// evaluate conditional header fields before Range so that Range and
	// conditions follow the same validator semantics
	switch evaluatePreconditions(c, etag, lastModified) {
	case preconditionFailed:
		// 412 responses still carry the representation's validators
		c.Response().Header.SetLastModified(lastModified)
		if etag != "" {
			c.Response().Header.Set(fiber.HeaderETag, etag)
		}
		return fiber.ErrPreconditionFailed
	case preconditionNotModified:
		// 304: no body, no entity headers, but validators are present
		a.setNotModified(c, etag, lastModified)
		return nil
	case preconditionNone, preconditionPassed:
	}

	status := fiber.StatusOK
	contentLength := fullLength
	var bodyStreamer io.Reader = fileReader

	// Range handling (only for representations with a known length)
	if fullLength >= 0 && rangeRequested(c) && ifRangeAllowsRange(c, etag, lastModified) {
		reqRange := c.Request().Header.Peek(fiber.HeaderRange)
		startPos, endPos, err := fasthttp.ParseByteRange(reqRange, fullLength)
		if err != nil {
			return fiber.ErrRequestedRangeNotSatisfiable
		}

		seekPos, err := fileReader.Seek(int64(startPos), io.SeekStart)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		if int64(startPos) != seekPos {
			return fiber.ErrRequestedRangeNotSatisfiable
		}

		contentLength = endPos - startPos + 1
		c.Response().Header.SetContentRange(startPos, endPos, fullLength)
		status = fiber.StatusPartialContent
	}

	// Last check before response headers are committed: the file may have been
	// deleted or replaced after it was opened. If it changed we must not
	// declare a 200/206 for content we can no longer deliver.
	if err := verifyUnchanged(fileReader, lastModified, fullLength); err != nil {
		return a.handleStaleFile(err)
	}

	// response headers describing the content actually returned
	c.Response().Header.SetLastModified(lastModified)
	if etag != "" {
		c.Response().Header.Set(fiber.HeaderETag, etag)
	}

	contentType := mime.PreferredTypeExt(fileExt)
	if contentType == "" {
		contentType = a.cfg.GenericServe.DefaultContentType
	}
	c.Response().Header.SetContentType(contentType)

	if fullLength >= 0 {
		c.Response().Header.Set(fiber.HeaderAcceptRanges, "bytes")
	}
	c.Response().Header.Set(fiber.HeaderXContentTypeOptions, "nosniff")

	// let upstream proxy handle delivery of files
	if a.cfg.GenericServe.UseXAccelHeader || a.cfg.GenericServe.UseXSendfileHeader {
		if a.cfg.GenericServe.UseXAccelHeader {
			c.Response().Header.Set("X-Accel-Redirect", fileName)
		}
		if a.cfg.GenericServe.UseXSendfileHeader {
			c.Response().Header.Set("X-Sendfile", fileName)
		}
		c.Status(status)
		return nil
	}

	// Guard every streamed body with a known length: if the backing file
	// disappears or is truncated/replaced while sending, the transfer ends with
	// an explicit error. fasthttp then aborts the response and closes the
	// connection, so the client never mistakes a truncated body for a complete
	// 200/206. The guardedReader implements io.Closer and becomes the single
	// owner of the underlying reader (which may be an io.LimitReader for Range
	// responses): fasthttp closes it once the transfer finishes.
	var stream io.Reader = bodyStreamer
	if contentLength >= 0 {
		stream = newGuardedReader(bodyStreamer, fileReader, int64(contentLength))
	}

	// transfer close ownership to the HTTP transport for the duration of the
	// body transfer
	streamOwnedByTransport = true

	// always flush headers
	//   chunked transfer encoding: directly answer client before first chunk
	//   no chunked transfer encoding and fs volume: will trigger faster sendfile syscall path
	c.Response().ImmediateHeaderFlush = true
	c.Response().SetBodyStream(stream, contentLength)
	c.Status(status)
	return nil
}

// verifyUnchanged restats the opened representation and fails when it no
// longer matches the validators captured when the reader was acquired.
func verifyUnchanged(fileReader volume.FileReader, lastModified time.Time, fullLength int) error {
	st, ok := fileReader.(stater)
	if !ok {
		// volume cannot restat (e.g. mem volume): the captured reader itself is
		// the stable representation
		return nil
	}
	info, err := st.Stat()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		return fmt.Errorf("genericserve: failed to stat open file: %w", err)
	}
	if fullLength >= 0 && (info.Size() != int64(fullLength) || !info.ModTime().Equal(lastModified)) {
		// file was replaced or truncated: the representation changed
		return os.ErrNotExist
	}
	return nil
}

// handleStaleFile maps a pre-header staleness detection to an explicit non-2xx
// response.
func (a *genericServe) handleStaleFile(err error) error {
	log := a.execCtx.Logger()
	log.With("error", err).Warn("file changed or disappeared before response was sent")
	if errors.Is(err, os.ErrNotExist) {
		return fiber.ErrNotFound
	}
	return fiber.ErrInternalServerError
}

// setNotModified writes a 304 Not Modified response without a body. It runs
// before any Content-* entity header is set by this handler, so only the
// representation validators are added; headers contributed by outer
// middleware (e.g. CORS) are left untouched.
func (a *genericServe) setNotModified(c *fiber.Ctx, etag string, lastModified time.Time) {
	c.Response().Header.SetLastModified(lastModified)
	if etag != "" {
		c.Response().Header.Set(fiber.HeaderETag, etag)
	}
	c.Status(fiber.StatusNotModified)
}
