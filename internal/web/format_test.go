package web

import (
	"testing"
	"time"
)

func TestFormatTime(t *testing.T) {
	if got := formatTime(time.Time{}); got != "never" {
		t.Fatalf("formatTime(zero) = %q, want never", got)
	}

	fixed := time.Date(2026, 12, 2, 12, 34, 56, 0, time.UTC)
	want := fixed.Local().Format(timestampLayout)
	if got := formatTime(fixed); got != want {
		t.Fatalf("formatTime = %q, want %q", got, want)
	}
}

func TestISOTime(t *testing.T) {
	if got := isoTime(time.Time{}); got != "" {
		t.Fatalf("isoTime(zero) = %q, want empty", got)
	}
	fixed := time.Date(2026, 12, 2, 12, 34, 56, 0, time.UTC)
	if got := isoTime(fixed); got != "2026-12-02T12:34:56Z" {
		t.Fatalf("isoTime = %q", got)
	}
}

func TestIntervalLabel(t *testing.T) {
	cases := map[time.Duration]string{
		15 * time.Minute: "15m",
		2 * time.Hour:    "2h",
		90 * time.Second: "1m30s",
	}
	for interval, want := range cases {
		if got := intervalLabel(interval); got != want {
			t.Fatalf("intervalLabel(%v) = %q, want %q", interval, got, want)
		}
	}
}
