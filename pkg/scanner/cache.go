package scanner

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
)

// CachedResponse is the outcome of one logical request. A response with a
// non-nil Err is a failed attempt: it is shared with callers that were
// waiting on the same in-flight request but is never stored in the cache, so
// a later probe against the same URL issues a fresh network call instead of
// replaying the failure.
type CachedResponse struct {
	Response *http.Response
	Body     []byte
	Err      error
}

func cacheKey(method, url string, headers http.Header, body []byte) string {
	h := md5.New()
	h.Write([]byte(method))
	h.Write([]byte(url))

	// Sort header keys for determinism
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte(strings.Join(headers[k], ",")))
	}

	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Scanner) cachedRequest(req *http.Request, body []byte) (*http.Response, []byte, error) {
	key := cacheKey(req.Method, req.URL.String(), req.Header, body)

	// singleflight ensures that, at any instant, at most one real network
	// call is in flight for a given request. Callers that arrive while that
	// call is running wait for it and share its result — including a failure
	// — so they never observe a different outcome than the caller that issued
	// the request.
	result, _, _ := s.inflight.Do(key, func() (any, error) {
		if cached, ok := s.cache.Load(key); ok {
			return cached, nil
		}

		cached := s.performRequest(key, req, body)
		return cached, nil
	})

	cached, ok := result.(*CachedResponse)
	if !ok {
		// Defensive: the flight function above always returns this type.
		return nil, nil, fmt.Errorf("unexpected inflight result %T", result)
	}
	if cached.Err != nil {
		return nil, nil, cached.Err
	}
	return cached.Response, cached.Body, nil
}

// performRequest executes exactly one real HTTP request and reads its body.
// Only a fully successful response is stored in the cache; connection errors,
// timeouts and body-read failures are returned to the caller but deliberately
// left out of the cache so a later probe can retry the request.
func (s *Scanner) performRequest(key string, req *http.Request, body []byte) *CachedResponse {
	reqCopy := req.Clone(req.Context())
	if body != nil {
		reqCopy.Body = io.NopCloser(strings.NewReader(string(body)))
	}

	resp, err := s.client.Do(reqCopy)
	if err != nil {
		slog.Error("Getting response", "method", req.Method, "url", req.URL.String(), "err", err)
		return &CachedResponse{Err: err}
	}
	defer func() {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, s.maxResponseSize))
	if err != nil {
		slog.Error("Reading response body", "method", req.Method, "url", req.URL.String(), "err", err)
		return &CachedResponse{Err: err}
	}

	if int64(len(respBody)) == s.maxResponseSize {
		slog.Warn("Response body truncated at size limit", "method", req.Method, "url", req.URL.String(), "limit", s.maxResponseSize)
	}

	resp.Body = nil // Clear to make it obvious this shouldn't be read

	cached := &CachedResponse{Response: resp, Body: respBody}
	s.cache.Store(key, cached)
	return cached
}
