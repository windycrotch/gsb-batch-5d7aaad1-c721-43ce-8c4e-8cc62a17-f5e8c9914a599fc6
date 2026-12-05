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
	"net/http"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// ---------------------------------------------------------------------------
// guardedReader
// ---------------------------------------------------------------------------

type stubReader struct {
	data      []byte
	pos       int
	readErr   error
	closeCnt  int
	panicOnCD bool
}

func (s *stubReader) Read(p []byte) (int, error) {
	if s.readErr != nil && s.pos >= len(s.data) {
		return 0, s.readErr
	}
	if s.pos >= len(s.data) {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.pos:])
	s.pos += n
	return n, nil
}

func (s *stubReader) Close() error {
	s.closeCnt++
	return nil
}

func TestGuardedReader_CompleteDelivery(t *testing.T) {
	inner := &stubReader{data: []byte("hello")}
	g := newGuardedReader(inner, inner, 5)

	got, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q want hello", got)
	}

	// the overrun probe fasthttp performs after a complete body must stay EOF
	var b [1]byte
	n, err := g.Read(b[:])
	if n != 0 || err != io.EOF {
		t.Fatalf("overrun probe: got n=%d err=%v, want 0/EOF", n, err)
	}
}

func TestGuardedReader_UnexpectedEOF(t *testing.T) {
	// advertises 10 bytes but only provides 5
	inner := &stubReader{data: []byte("short")}
	g := newGuardedReader(inner, inner, 10)

	_, err := io.ReadAll(g)
	if !errors.Is(err, errIncompleteTransfer) {
		t.Fatalf("expected errIncompleteTransfer, got %v", err)
	}
}

func TestGuardedReader_PropagatesReadError(t *testing.T) {
	sentinel := errors.New("disk vanished")
	inner := &stubReader{data: []byte("abc"), readErr: sentinel}
	g := newGuardedReader(inner, inner, 10)

	_, err := io.ReadAll(g)
	if !errors.Is(err, errIncompleteTransfer) || !errors.Is(err, sentinel) {
		t.Fatalf("expected joined incomplete+sentinel error, got %v", err)
	}
}

func TestGuardedReader_CloseIsIdempotentAndClosesUnderlying(t *testing.T) {
	inner := &stubReader{data: []byte("x")}
	g := newGuardedReader(io.LimitReader(inner, 1), inner, 1)

	// mirrors a Range response: the data reader is a LimitReader without Close,
	// but the underlying reader must still be closed exactly once
	if err := g.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if inner.closeCnt != 1 {
		t.Fatalf("underlying close count = %d, want 1", inner.closeCnt)
	}
}

// ---------------------------------------------------------------------------
// ETag matching
// ---------------------------------------------------------------------------

func TestETagMatches(t *testing.T) {
	const etag = `"abc-10"`
	cases := []struct {
		name   string
		header string
		want   bool
	}{
		{"exact", etag, true},
		{"list containing match", `"x-1", ` + etag + `, "y-2"`, true},
		{"wildcard", "*", true},
		{"non matching", `"other-9"`, false},
		{"weak tag never matches strong validator", `W/` + etag, false},
		{"empty server etag", etag, false}, // overridden below
	}
	for i, tc := range cases {
		serverETag := etag
		if i == len(cases)-1 {
			serverETag = ""
		}
		if got := etagMatches(tc.header, serverETag); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// precondition evaluation
// ---------------------------------------------------------------------------

func newConditionalCtx(headers map[string]string) *fiber.Ctx {
	app := fiber.New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{})
	for k, v := range headers {
		c.Request().Header.Set(k, v)
	}
	return c
}

func TestEvaluatePreconditions(t *testing.T) {
	mod := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	etag := `"mod-100"`
	httpDate := func(ts time.Time) string { return ts.UTC().Format(http.TimeFormat) }

	cases := []struct {
		name    string
		headers map[string]string
		want    preconditionResult
	}{
		{"no conditions", nil, preconditionNone},
		{
			"If-None-Match hit",
			map[string]string{"If-None-Match": etag},
			preconditionNotModified,
		},
		{
			"If-None-Match wildcard hit",
			map[string]string{"If-None-Match": "*"},
			preconditionNotModified,
		},
		{
			"If-None-Match miss",
			map[string]string{"If-None-Match": `"other-1"`},
			preconditionPassed,
		},
		{
			"If-Modified-Since future => not modified",
			map[string]string{"If-Modified-Since": httpDate(mod.Add(time.Hour))},
			preconditionNotModified,
		},
		{
			"If-Modified-Since past => modified",
			map[string]string{"If-Modified-Since": httpDate(mod.Add(-time.Hour))},
			preconditionPassed,
		},
		{
			"If-Match hit",
			map[string]string{"If-Match": etag},
			preconditionPassed,
		},
		{
			"If-Match miss",
			map[string]string{"If-Match": `"other-1"`},
			preconditionFailed,
		},
		{
			"If-Match wildcard",
			map[string]string{"If-Match": "*"},
			preconditionPassed,
		},
		{
			"If-Unmodified-Since future => passed",
			map[string]string{"If-Unmodified-Since": httpDate(mod.Add(time.Hour))},
			preconditionPassed,
		},
		{
			"If-Unmodified-Since past => failed",
			map[string]string{"If-Unmodified-Since": httpDate(mod.Add(-time.Hour))},
			preconditionFailed,
		},
		{
			"If-Match takes precedence over If-None-Match",
			map[string]string{"If-Match": `"other-1"`, "If-None-Match": etag},
			preconditionFailed,
		},
		{
			"If-None-Match miss suppresses If-Modified-Since hit",
			map[string]string{
				"If-None-Match":     `"other-1"`,
				"If-Modified-Since": httpDate(mod.Add(time.Hour)),
			},
			preconditionPassed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newConditionalCtx(tc.headers)
			if got := evaluatePreconditions(c, etag, mod); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestIfRangeAllowsRange(t *testing.T) {
	mod := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	etag := `"r-10"`
	httpDate := func(ts time.Time) string { return ts.UTC().Format(http.TimeFormat) }

	cases := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"no If-Range always allows", nil, true},
		{"matching etag allows", map[string]string{"If-Range": etag}, true},
		{"mismatching etag denies", map[string]string{"If-Range": `"old-9"`}, false},
		{"future date allows", map[string]string{"If-Range": httpDate(mod.Add(time.Hour))}, true},
		{"past date denies", map[string]string{"If-Range": httpDate(mod.Add(-time.Hour))}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newConditionalCtx(tc.headers)
			if got := ifRangeAllowsRange(c, etag, mod); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
