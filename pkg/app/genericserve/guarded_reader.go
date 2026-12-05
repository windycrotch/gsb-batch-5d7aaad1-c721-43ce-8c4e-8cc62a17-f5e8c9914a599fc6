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
	"errors"
	"io"
	"sync"
)

// errIncompleteTransfer is returned when a response body ended before the
// number of bytes declared in Content-Length was delivered, e.g. because the
// underlying file was deleted or replaced while it was being sent.
//
// fasthttp aborts the response and closes the connection when the body stream
// returns an error, so the client observes an incomplete response instead of
// a truncated one presented as a successful 200/206.
var errIncompleteTransfer = errors.New("genericserve: incomplete transfer: source file changed or disappeared")

// guardedReader wraps a file reader and guarantees that a body which ends
// before the advertised Content-Length is delivered is reported as an
// explicit error rather than a successful end of body.
//
// It owns the wrapped reader's lifecycle: fasthttp closes a streamed body via
// io.Closer once the transfer finishes, and Close is idempotent. The closer is
// kept separate from the data reader because the latter may be an
// io.LimitReader (Range responses), which does not implement io.Closer and
// would otherwise leak the underlying descriptor.
//
// Once all expected bytes have been delivered the representation is complete:
// further reads (including the EOF probe fasthttp performs to detect an
// overrun, see fixedSizeBodyWriter.ReadFrom) simply return io.EOF.
//
// The wrapper deliberately does not implement io.WriterTo so fasthttp cannot
// take the sendfile fast path, which is what makes every read error surface
// here regardless of platform.
type guardedReader struct {
	r        io.Reader
	closer   io.Closer
	expected int64 // bytes that must still be delivered

	closeOnce sync.Once
	closeErr  error
}

var (
	_ io.Reader = &guardedReader{}
	_ io.Closer = &guardedReader{}
)

func newGuardedReader(r io.Reader, closer io.Closer, expected int64) *guardedReader {
	return &guardedReader{r: r, closer: closer, expected: expected}
}

func (g *guardedReader) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	g.expected -= int64(n)

	if err == io.EOF {
		if g.expected > 0 {
			// body ended before the advertised Content-Length was delivered
			return n, errIncompleteTransfer
		}
		// all bytes delivered: a normal end of body (or an overrun probe)
		return n, io.EOF
	}
	if err != nil {
		// surface read failures (e.g. deleted/replaced backing storage) as an
		// explicit, recognizable error
		return n, errors.Join(errIncompleteTransfer, err)
	}
	return n, nil
}

// Close closes the underlying reader exactly once.
func (g *guardedReader) Close() error {
	g.closeOnce.Do(func() {
		if g.closer != nil {
			g.closeErr = g.closer.Close()
		}
	})
	return g.closeErr
}
