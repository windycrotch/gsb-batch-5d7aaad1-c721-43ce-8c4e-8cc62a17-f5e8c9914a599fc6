package web

import (
	"net/http"
	"time"
)

const (
	sortCookieName = "repoherder_sort"
	viewCookieName = "repoherder_view"
	viewComfort    = "comfortable"
	viewCompact    = "compact"
	preferenceTTL  = 365 * 24 * time.Hour
)

func validView(value string) bool {
	return value == viewComfort || value == viewCompact
}

// repoPrefs resolves the sort and view preference from the query first, then
// the saved cookie, then the defaults.
func (s *Server) repoPrefs(r *http.Request) (string, string) {
	sortMode := r.URL.Query().Get("sort")
	if !validSortMode(sortMode) {
		sortMode = ""
		if cookie, err := r.Cookie(sortCookieName); err == nil && validSortMode(cookie.Value) {
			sortMode = cookie.Value
		}
	}
	if sortMode == "" {
		sortMode = sortCategory
	}

	view := r.URL.Query().Get("view")
	if !validView(view) {
		view = ""
		if cookie, err := r.Cookie(viewCookieName); err == nil && validView(cookie.Value) {
			view = cookie.Value
		}
	}
	if view == "" {
		view = viewComfort
	}
	return sortMode, view
}

// saveRepoPrefs persists an explicit query choice. Invalid or missing query
// values leave the existing cookie alone.
func (s *Server) saveRepoPrefs(w http.ResponseWriter, r *http.Request) {
	if sortMode := r.URL.Query().Get("sort"); validSortMode(sortMode) {
		s.setPreferenceCookie(w, sortCookieName, sortMode)
	}
	if view := r.URL.Query().Get("view"); validView(view) {
		s.setPreferenceCookie(w, viewCookieName, view)
	}
}

func (s *Server) setPreferenceCookie(w http.ResponseWriter, name, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(preferenceTTL.Seconds()),
		Expires:  s.now().Add(preferenceTTL),
	})
}
