package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/desynkro/repoherder/internal/config"
)

func TestRepoPrefsDefaults(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	request := httptest.NewRequest("GET", "/", nil)

	sortMode, view := server.repoPrefs(request)
	if sortMode != sortCategory {
		t.Fatalf("sort = %q, want %q", sortMode, sortCategory)
	}
	if view != viewComfort {
		t.Fatalf("view = %q, want %q", view, viewComfort)
	}
}

func TestRepoPrefsQuery(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	request := httptest.NewRequest("GET", "/?sort=name&view=compact", nil)

	sortMode, view := server.repoPrefs(request)
	if sortMode != sortName || view != viewCompact {
		t.Fatalf("prefs = %q/%q, want %q/%q", sortMode, view, sortName, viewCompact)
	}
}

func TestRepoPrefsCookies(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	request := httptest.NewRequest("GET", "/", nil)
	request.AddCookie(&http.Cookie{Name: sortCookieName, Value: sortOwner})
	request.AddCookie(&http.Cookie{Name: viewCookieName, Value: viewCompact})

	sortMode, view := server.repoPrefs(request)
	if sortMode != sortOwner || view != viewCompact {
		t.Fatalf("prefs = %q/%q, want %q/%q", sortMode, view, sortOwner, viewCompact)
	}
}

func TestRepoPrefsQueryBeatsCookie(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	request := httptest.NewRequest("GET", "/?sort=name&view=comfortable", nil)
	request.AddCookie(&http.Cookie{Name: sortCookieName, Value: sortOwner})
	request.AddCookie(&http.Cookie{Name: viewCookieName, Value: viewCompact})

	sortMode, view := server.repoPrefs(request)
	if sortMode != sortName || view != viewComfort {
		t.Fatalf("prefs = %q/%q, want %q/%q", sortMode, view, sortName, viewComfort)
	}
}

func TestRepoPrefsIgnoresInvalidValues(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	request := httptest.NewRequest("GET", "/?sort=nope&view=huge", nil)
	request.AddCookie(&http.Cookie{Name: sortCookieName, Value: sortUpdated})
	request.AddCookie(&http.Cookie{Name: viewCookieName, Value: viewCompact})

	sortMode, view := server.repoPrefs(request)
	if sortMode != sortUpdated || view != viewCompact {
		t.Fatalf("prefs = %q/%q, want %q/%q", sortMode, view, sortUpdated, viewCompact)
	}
}
