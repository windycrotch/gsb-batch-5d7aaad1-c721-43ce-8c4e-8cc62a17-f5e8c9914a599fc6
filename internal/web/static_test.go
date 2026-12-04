package web_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestStaticCSSIsServed(t *testing.T) {
	env := newTestEnv(t)
	response, err := env.client.Get(env.server.URL + "/static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/app.css = %d, want 200", response.StatusCode)
	}
	if contentType := response.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/css") {
		t.Fatalf("Content-Type = %q, want text/css", contentType)
	}
}

func TestAppJSIsServed(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{"/static/app.js"} {
		response, err := env.client.Get(env.server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			t.Fatalf("GET %s = %d, want 200", path, response.StatusCode)
		}
		if contentType := response.Header.Get("Content-Type"); !strings.Contains(contentType, "javascript") {
			response.Body.Close()
			t.Fatalf("Content-Type for %s = %q, want JavaScript", path, contentType)
		}
		response.Body.Close()
	}
}

func TestBrandAssetsAreServed(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{
		"/static/brand/favicon.svg",
		"/static/brand/logo.svg",
		"/static/brand/icon.svg",
		"/static/brand/banner.svg",
		"/static/brand/lockup.svg",
		"/static/brand/lockup-dark.svg",
		"/static/brand/lockup-auth.svg",
		"/static/brand/lockup-auth-dark.svg",
		"/static/fonts/manrope-latin.woff2",
		"/static/fonts/openmono-latin.woff2",
	} {
		response, err := env.client.Get(env.server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, response.StatusCode)
		}
	}
}
