package web

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestLoginLimiterLocksAfterFiveFailures(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	limiter := newLoginLimiter()
	limiter.now = func() time.Time { return now }

	for attempt := 0; attempt < 5; attempt++ {
		if !limiter.Allowed("192.0.2.1") {
			t.Fatalf("attempt %d was blocked too early", attempt+1)
		}
		limiter.Fail("192.0.2.1")
	}
	if limiter.Allowed("192.0.2.1") {
		t.Fatal("limiter did not block the sixth attempt")
	}

	now = now.Add(15 * time.Minute)
	if !limiter.Allowed("192.0.2.1") {
		t.Fatal("limiter did not reset after the window")
	}
}

func TestLoginLimiterSeparatesClients(t *testing.T) {
	limiter := newLoginLimiter()
	for attempt := 0; attempt < 5; attempt++ {
		limiter.Fail("192.0.2.1")
	}
	if !limiter.Allowed("198.51.100.2") {
		t.Fatal("one client's failures blocked another client")
	}
}

func TestSameOrigin(t *testing.T) {
	server := &Server{}

	request := httptest.NewRequest("POST", "/repos", nil)
	request.Host = "repoherder.example"
	request.Header.Set("Origin", "https://repoherder.example")
	if !server.sameOrigin(request) {
		t.Fatal("matching origin was rejected")
	}

	request.Header.Set("Origin", "https://evil.example")
	if server.sameOrigin(request) {
		t.Fatal("cross-origin request was accepted")
	}

	request.Header.Del("Origin")
	if !server.sameOrigin(request) {
		t.Fatal("non-browser request without Origin was rejected")
	}
}
