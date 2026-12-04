package web

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/desynkro/repoherder/internal/config"
)

func originTestServer(publicURL string) *Server {
	return &Server{
		cfg:    config.Config{PublicURL: publicURL},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestSameOriginDirect(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "localhost:8080"
	request.Header.Set("Origin", "http://localhost:8080")

	if !originTestServer("").sameOrigin(request) {
		t.Fatal("matching direct origin was rejected")
	}
}

func TestSameOriginPublicURL(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "repoherder:8080"
	request.Header.Set("Origin", "https://repo.example.com")

	if !originTestServer("https://repo.example.com").sameOrigin(request) {
		t.Fatal("configured public URL was rejected")
	}
}

func TestSameOriginSecFetchSiteFallback(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "repoherder:8080"
	request.Header.Set("Origin", "http://localhost:8080")
	request.Header.Set("Sec-Fetch-Site", "same-origin")

	if !originTestServer("").sameOrigin(request) {
		t.Fatal("same-origin Sec-Fetch-Site was rejected")
	}
}

func TestSameOriginNull(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "localhost:8080"
	request.Header.Set("Origin", "null")

	if !originTestServer("").sameOrigin(request) {
		t.Fatal("null origin was rejected")
	}
}

func TestSameOriginRefererFallback(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "repoherder:8080"
	request.Header.Set("Referer", "https://repo.example.com/setup")

	if !originTestServer("https://repo.example.com").sameOrigin(request) {
		t.Fatal("matching Referer was rejected")
	}
}

func TestSameOriginRejectsCrossOrigin(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "localhost:8080"
	request.Header.Set("Origin", "https://evil.example")

	if originTestServer("").sameOrigin(request) {
		t.Fatal("cross-origin request was accepted")
	}
}

func TestSameOriginAllowsNonBrowserRequests(t *testing.T) {
	request := httptest.NewRequest("POST", "/setup", nil)
	request.Host = "localhost:8080"

	if !originTestServer("").sameOrigin(request) {
		t.Fatal("request without Origin or Referer was rejected")
	}
}
