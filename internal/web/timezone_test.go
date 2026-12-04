package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestReplaceBackupPathUsesBrowserTimezone(t *testing.T) {
	fixed := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := &Server{now: func() time.Time { return fixed }}

	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(&http.Cookie{Name: tzCookieName, Value: url.QueryEscape("Asia/Manila")})

	got := s.replaceBackupPath(request, "/repos/owner/repo")
	want := "/repos/owner/repo.bak.20261204-200000"
	if got != want {
		t.Fatalf("backup path = %q, want %q", got, want)
	}
}

func TestReplaceBackupPathFallsBackToServerTimezone(t *testing.T) {
	fixed := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s := &Server{now: func() time.Time { return fixed }}

	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(&http.Cookie{Name: tzCookieName, Value: "Not/AZone"})

	got := s.replaceBackupPath(request, "/repos/owner/repo")
	want := "/repos/owner/repo.bak." + fixed.In(time.Local).Format("20060102-150405")
	if got != want {
		t.Fatalf("backup path = %q, want %q", got, want)
	}
}
