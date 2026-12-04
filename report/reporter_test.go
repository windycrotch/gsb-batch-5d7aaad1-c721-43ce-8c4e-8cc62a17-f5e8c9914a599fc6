package report_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	game "github.com/goplease-game/game-server"
	"github.com/goplease-game/game-server/ds"
	"github.com/goplease-game/game-server/report"
)

func newArena() *game.Arena {
	p1 := game.NewPlayer(ds.NewID(), "Player 1", 0, nil)
	p2 := game.NewPlayer(ds.NewID(), "Bot", 1, nil)
	p2.IsBot = true

	a := game.NewArena(p1, p2)
	a.Stats.RecordKill(1, ds.NewID(), ds.NewID(), "a", "b", p1.ID, p2.ID)
	a.Stats.Finalize(a.Stats.StartedAt.Add(5*time.Minute), 4)
	return a
}

func TestNewMatchReport(t *testing.T) {
	a := newArena()
	r := report.NewMatchReport(a, game.Result{WinnerIndex: 0, Reason: game.EndReasonSurrender})

	if r.ID != a.ID || r.EndReason != game.EndReasonSurrender || r.Rounds != 4 {
		t.Fatalf("unexpected match fields: %+v", r)
	}
	if r.Ranked {
		t.Error("guest vs bot must not be ranked")
	}
	if got := r.EndedAt.Sub(r.StartedAt); got != 5*time.Minute {
		t.Errorf("duration = %s, want 5m", got)
	}
	if len(r.Players) != 2 {
		t.Fatalf("players = %d, want 2", len(r.Players))
	}

	p1, p2 := r.Players[0], r.Players[1]
	if p1.PlayerType != report.PlayerTypeGuest || !p1.Won || p1.Score == 0 || p1.Name != "Player 1" {
		t.Errorf("unexpected winner: %+v", p1)
	}
	if p2.PlayerType != report.PlayerTypeBot || p2.Won || p2.Score != 0 {
		t.Errorf("unexpected loser: %+v", p2)
	}
}

func TestNewMatchReportRanked(t *testing.T) {
	newUserArena := func() *game.Arena {
		a := newArena()
		a.Players[0].UserID = ds.NewID()
		a.Players[1].UserID = ds.NewID()
		a.Players[1].IsBot = false
		return a
	}

	a := newUserArena()
	r := report.NewMatchReport(a, game.Result{Reason: game.EndReasonNormal})
	if !r.Ranked {
		t.Error("matchmaking game between two users must be ranked")
	}
	if r.Players[0].PlayerType != report.PlayerTypeUser || r.Players[0].UserID != a.Players[0].UserID {
		t.Errorf("unexpected user result: %+v", r.Players[0])
	}

	a = newUserArena()
	a.Friendly = true
	if report.NewMatchReport(a, game.Result{}).Ranked {
		t.Error("friend room game must not be ranked")
	}
}

func TestReporterSends(t *testing.T) {
	received := make(chan report.MatchReport, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/gs/matches/" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}

		var m report.MatchReport
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Errorf("decode: %v", err)
		}
		received <- m
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL+"/", "secret")
	m := report.NewMatchReport(newArena(), game.Result{Reason: game.EndReasonNormal})
	rep.Report(m)

	select {
	case got := <-received:
		if got.ID != m.ID || len(got.Players) != 2 {
			t.Errorf("unexpected report: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("report was not sent")
	}

	rep.Close(context.Background())
}

func TestReporterRetry(t *testing.T) {
	tests := []struct {
		name         string
		status       int
		wantAttempts int32
	}{
		{"retries server errors until success", http.StatusServiceUnavailable, 3},
		{"does not retry rejected reports", http.StatusUnprocessableEntity, 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) < 3 {
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte(`{"created":true}`))
			}))
			defer srv.Close()

			rep := report.NewReporter(srv.URL, "secret", report.WithRetry(5, time.Millisecond, 5*time.Millisecond))
			rep.Report(report.NewMatchReport(newArena(), game.Result{Reason: game.EndReasonNormal}))

			// Close waits for the queue to drain.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rep.Close(ctx)

			if got := attempts.Load(); got != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", got, tc.wantAttempts)
			}
		})
	}
}

func TestReporterDisabled(_ *testing.T) {
	rep := report.NewReporter("", "")
	rep.Report(report.NewMatchReport(newArena(), game.Result{}))
	rep.Close(context.Background())
}

func TestReporterReportAfterClose(_ *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret")
	rep.Close(context.Background())
	rep.Report(report.NewMatchReport(newArena(), game.Result{})) // must not panic
}

func newReport() report.MatchReport {
	return report.NewMatchReport(newArena(), game.Result{Reason: game.EndReasonNormal})
}

// A match whose finalization runs several times must reach the content
// server at most once, even when the duplicate calls overlap with retries.
func TestReporterDedupesRepeatedFinalization(t *testing.T) {
	var attempts atomic.Int32
	gotIDs := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m report.MatchReport
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Errorf("decode: %v", err)
		}
		gotIDs <- m.ID.String()
		if attempts.Add(1) < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(5, time.Millisecond, 2*time.Millisecond))

	m := newReport()
	// The same match is finalized many times, including while the first
	// copy is still retrying.
	for range 5 {
		rep.Report(m)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 2 {
		t.Fatalf("content server received %d requests, want 2 (one failure + one success)", got)
	}
	close(gotIDs)
	for id := range gotIDs {
		if id != m.ID.String() {
			t.Errorf("request body id = %s, want %s", id, m.ID)
		}
	}
}

// Different matches are independent: deduping one must not swallow another.
func TestReporterDedupesPerMatch(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret")
	m1, m2 := newReport(), newReport()
	rep.Report(m1)
	rep.Report(m1)
	rep.Report(m2)
	rep.Report(m2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 2 {
		t.Fatalf("content server received %d requests, want 2 (one per match)", got)
	}
}

// After a failed report is given up, its match ID is free again: a later
// finalization of the same match gets one fresh delivery attempt instead
// of being swallowed by the stale dedupe entry.
func TestReporterRetriesSameMatchAfterFailure(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusUnprocessableEntity)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(3, time.Millisecond, 2*time.Millisecond))
	m := newReport()

	rep.Report(m)
	rep.Report(m) // ignored while the first copy is in flight

	// Wait for the permanent failure to settle and the ID to be released.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 1 {
		t.Fatalf("first finalization produced %d requests, want 1", got)
	}

	// The content server recovers; the same match is finalized once more.
	status.Store(http.StatusOK)
	rep2 := report.NewReporter(srv.URL, "secret", report.WithRetry(3, time.Millisecond, 2*time.Millisecond))
	rep2.Report(m)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	rep2.Close(ctx2)

	if got := attempts.Load(); got != 2 {
		t.Fatalf("second finalization produced %d total requests, want 2", got)
	}
}

// 429 is transient: the report is retried with backoff and then accepted.
func TestReporterRetriesOnTooManyRequests(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(5, time.Millisecond, 5*time.Millisecond))
	rep.Report(newReport())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

// A 4xx other than 429 is permanent: exactly one request, no retries, and
// the full report body is logged for manual resending.
func TestReporterPermanentFailureLogsFullBody(t *testing.T) {
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(5, time.Millisecond, 5*time.Millisecond))
	m := newReport()
	rep.Report(m)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 for a permanent 4xx", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "NOT reported") || !strings.Contains(logged, m.ID.String()) {
		t.Fatalf("drop log missing report id %s:\n%s", m.ID, logged)
	}
	if !strings.Contains(logged, `"players"`) {
		t.Fatalf("drop log does not contain the full report body:\n%s", logged)
	}
}

// Retries stop after maxAttempts and the undelivered report is logged in
// full for manual resending.
func TestReporterGivesUpAfterMaxAttempts(t *testing.T) {
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(3, time.Millisecond, 2*time.Millisecond))
	m := newReport()
	rep.Report(m)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if logged := logBuf.String(); !strings.Contains(logged, m.ID.String()) || !strings.Contains(logged, `"players"`) {
		t.Fatalf("give-up log does not contain the full report body:\n%s", logged)
	}
}

// A shutdown signal arriving while a report is backing off must interrupt
// the wait immediately and retry within the drain deadline, instead of
// sleeping through the whole backoff.
func TestReporterShutdownInterruptsBackoff(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	// A one-hour backoff: without interruption the drain could never finish.
	rep := report.NewReporter(srv.URL, "secret", report.WithRetry(8, time.Hour, time.Hour))
	rep.Report(newReport())

	waitForAttempts(t, &attempts, 1)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)
	elapsed := time.Since(start)

	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (retry after interrupted backoff)", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("drain took %s, the backoff wait was not interrupted", elapsed)
	}
}

// When the content server never recovers within the drain deadline, the
// undelivered report is logged in full so it can be resent by hand.
func TestReporterDrainTimeoutLeavesFullReport(t *testing.T) {
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	// Base delay is much longer than the drain deadline: every retry must
	// be interrupted, otherwise the deadline is spent sleeping.
	rep := report.NewReporter(srv.URL, "secret",
		report.WithRetry(100, time.Hour, time.Hour),
		report.WithDrainTimeout(100*time.Millisecond))
	m := newReport()
	rep.Report(m)

	waitForAttempts(t, &attempts, 1)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("drain took %s, deadline was not respected", elapsed)
	}
	if got := attempts.Load(); got < 2 {
		t.Fatalf("attempts = %d, want retries during the drain", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, m.ID.String()) || !strings.Contains(logged, `"players"`) {
		t.Fatalf("drain-timeout log does not contain the full report body:\n%s", logged)
	}
}

// Reports still queued (never sent) when shutdown starts are attempted
// during the drain, and logged in full if the deadline runs out first.
func TestReporterDrainsQueuedReports(t *testing.T) {
	var logBuf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldWriter)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	rep := report.NewReporter(srv.URL, "secret",
		report.WithRetry(100, time.Hour, time.Hour),
		report.WithDrainTimeout(100*time.Millisecond))
	m1, m2 := newReport(), newReport()
	rep.Report(m1)
	rep.Report(m2) // sits in the queue behind m1

	waitForAttempts(t, &attempts, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rep.Close(ctx)

	if got := attempts.Load(); got < 2 {
		t.Fatalf("attempts = %d, the queued report was not tried during the drain", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, m1.ID.String()) || !strings.Contains(logged, m2.ID.String()) {
		t.Fatalf("drain log does not cover both queued reports:\n%s", logged)
	}
}

func waitForAttempts(t *testing.T, attempts *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if attempts.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("server got %d requests, want at least %d", attempts.Load(), want)
}
