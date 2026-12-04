package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// normalizeHTTPValue renders a decoded JSON value as the string stored in the
// KV entry. The Kache KV model is string-based on both entries, so HTTP and
// TCP writes converge on identical values and AOF/RDB records.
func normalizeHTTPValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

// resolveExpiry extracts an optional expiration from query parameters (which
// take precedence) and from a JSON envelope body. Supported knobs mirror the
// TCP SET modifiers so the two entries have identical TTL semantics:
//
//	ttl / ex / seconds : relative seconds
//	ttl_ms / px        : relative milliseconds
//	expires_at / exat  : absolute Unix seconds
//	pxat               : absolute Unix milliseconds
//
// A nil result means the key is written without expiration.
func resolveExpiry(c *gin.Context, envelope map[string]any) (*time.Time, error) {
	if v, ok := c.GetQuery("ttl"); ok {
		return relativeSeconds(v, "ttl")
	}
	if v, ok := c.GetQuery("ex"); ok {
		return relativeSeconds(v, "ex")
	}
	if v, ok := c.GetQuery("seconds"); ok {
		return relativeSeconds(v, "seconds")
	}
	if v, ok := c.GetQuery("ttl_ms"); ok {
		return relativeMillis(v, "ttl_ms")
	}
	if v, ok := c.GetQuery("px"); ok {
		return relativeMillis(v, "px")
	}
	if v, ok := c.GetQuery("expires_at"); ok {
		return absoluteSeconds(v, "expires_at")
	}
	if v, ok := c.GetQuery("exat"); ok {
		return absoluteSeconds(v, "exat")
	}
	if v, ok := c.GetQuery("pxat"); ok {
		return absoluteMillis(v, "pxat")
	}

	if envelope != nil {
		if v, ok := envelopeString(envelope, "ttl"); ok {
			return relativeSeconds(v, "ttl")
		}
		if v, ok := envelopeString(envelope, "expires_in"); ok {
			return relativeSeconds(v, "expires_in")
		}
		if v, ok := envelopeString(envelope, "seconds"); ok {
			return relativeSeconds(v, "seconds")
		}
		if v, ok := envelopeString(envelope, "ttl_ms"); ok {
			return relativeMillis(v, "ttl_ms")
		}
		if v, ok := envelopeString(envelope, "px"); ok {
			return relativeMillis(v, "px")
		}
		if v, ok := envelopeString(envelope, "expires_at"); ok {
			return absoluteSeconds(v, "expires_at")
		}
		if v, ok := envelopeString(envelope, "exat"); ok {
			return absoluteSeconds(v, "exat")
		}
		if v, ok := envelopeString(envelope, "pxat"); ok {
			return absoluteMillis(v, "pxat")
		}
	}
	return nil, nil
}

func relativeSeconds(raw, field string) (*time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("invalid %s: must be a positive integer number of seconds", field)
	}
	at := time.Now().Add(time.Duration(n) * time.Second)
	return &at, nil
}

func relativeMillis(raw, field string) (*time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("invalid %s: must be a positive integer number of milliseconds", field)
	}
	at := time.Now().Add(time.Duration(n) * time.Millisecond)
	return &at, nil
}

func absoluteSeconds(raw, field string) (*time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: must be a Unix timestamp in seconds", field)
	}
	at := time.Unix(n, 0)
	return &at, nil
}

func absoluteMillis(raw, field string) (*time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: must be a Unix timestamp in milliseconds", field)
	}
	at := time.UnixMilli(n)
	return &at, nil
}

// envelopeString renders a JSON envelope field as a string. Decoded bodies use
// json.Number (UseNumber), but plain float64/string values are accepted too.
func envelopeString(m map[string]any, key string) (string, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case int:
		return strconv.Itoa(x), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return fmt.Sprintf("%v", x), true
	}
}

// getTTL reports the remaining lifetime of a key over HTTP, mirroring the
// RESP TTL/PTTL semantics: 404 for missing/expired keys, ttl -1 for keys
// without expiry.
func (s *HTTPServer) getTTL(c *gin.Context) {
	key := c.Param("key")
	ttl := s.store.TTL(key)

	if ttl < 0 && ttl != -1*time.Second {
		c.JSON(http.StatusNotFound, gin.H{"key": key, "exists": false, "ttl": -2})
		return
	}
	if ttl == -1*time.Second {
		c.JSON(http.StatusOK, gin.H{
			"key":                key,
			"exists":             true,
			"persistent":         true,
			"ttl_seconds":        -1,
			"ttl_ms":             -1,
			"expires_at_unix_ms": nil,
		})
		return
	}

	resp := gin.H{
		"key":         key,
		"exists":      true,
		"persistent":  false,
		"ttl_seconds": int64(ttl.Seconds()),
		"ttl_ms":      ttl.Milliseconds(),
	}
	if deadline, ok := s.store.ExpiresAt(key); ok && deadline != nil {
		resp["expires_at_unix_ms"] = deadline.UnixMilli()
	}
	c.JSON(http.StatusOK, resp)
}

// expireKey sets (or replaces) the TTL of an existing key via HTTP. The TTL
// is supplied with the same knobs as POST /v1/kv/:key (query string or JSON
// body). It returns 404 when the key does not exist.
func (s *HTTPServer) expireKey(c *gin.Context) {
	key := c.Param("key")

	var envelope map[string]any
	if raw, err := io.ReadAll(c.Request.Body); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&envelope); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body: " + err.Error()})
			return
		}
	}

	expiry, err := resolveExpiry(c, envelope)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if expiry == nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "a TTL parameter is required (ttl, ttl_ms, expires_at, pxat, ...)",
		})
		return
	}

	if !s.store.ExpireAt(key, *expiry) {
		c.JSON(http.StatusNotFound, gin.H{"error": "key not found", "key": key})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"key":                key,
		"updated":            true,
		"expires_at_unix_ms": expiry.UnixMilli(),
		"ttl_ms":             time.Until(*expiry).Milliseconds(),
	})
}
