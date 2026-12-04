package mcp

import (
	"strconv"
	"testing"
	"time"
)

// When the table is full and every session was used at the same time as the
// clock shows now (a coarse clock), a new session pushes out one of them and
// open returns.
func TestOpenPushesOutOneWhenAllWereUsedNow(t *testing.T) {
	h := NewHTTP(func() *Server { return &Server{} })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return at }
	for i := 0; i < maxSessions; i++ {
		h.sessions[strconv.Itoa(i)] = &httpSession{used: at}
	}
	done := make(chan string, 1)
	go func() {
		s, id := h.open()
		h.done(s)
		done <- id
	}()
	select {
	case id := <-done:
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.sessions) != maxSessions || h.sessions[id] == nil {
			t.Fatalf("%d sessions, new one kept: %v", len(h.sessions), h.sessions[id] != nil)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open did not return: it loops with the lock held")
	}
}

// A new session pushes out the oldest one and gets the time of the clock.
func TestOpenPushesOutTheOldest(t *testing.T) {
	h := NewHTTP(func() *Server { return &Server{} })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return at }
	for i := 0; i < maxSessions; i++ {
		h.sessions[strconv.Itoa(i)] = &httpSession{used: at.Add(time.Duration(i-maxSessions) * time.Second)}
	}
	s, id := h.open()
	h.done(s)
	if h.sessions["0"] != nil {
		t.Fatal("the oldest session was not the one pushed out")
	}
	if h.sessions[id] == nil || !h.sessions[id].used.Equal(at) {
		t.Fatalf("new session %v", h.sessions[id])
	}
}

// A session with a request that has not ended (a long wait) is not pushed
// out while a session with no request is there, even when it is older; and
// when the request ends, the session counts as used then.
func TestOpenKeepsASessionWithARequest(t *testing.T) {
	h := NewHTTP(func() *Server { return &Server{} })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return at }
	for i := 0; i < maxSessions; i++ {
		h.sessions[strconv.Itoa(i)] = &httpSession{used: at.Add(time.Duration(i-maxSessions) * time.Second)}
	}
	waiting := h.lookup("0") // the oldest starts a long wait
	h.sessions["0"].used = at.Add(-time.Hour)
	s, id := h.open()
	h.done(s)
	if h.sessions["0"] == nil {
		t.Fatal("the session with a request was pushed out")
	}
	if h.sessions["1"] != nil {
		t.Fatal("the oldest session with no request was not the one pushed out")
	}
	at = at.Add(time.Minute)
	h.done(waiting)
	if got := h.sessions["0"]; got.busy != 0 || !got.used.Equal(at) {
		t.Fatalf("after the wait: busy %d, used %v", got.busy, got.used)
	}
	if h.sessions[id] == nil {
		t.Fatal("the new session is gone")
	}
}

// When every session has a request, a new session still pushes out the
// oldest one, so open returns.
func TestOpenPushesOutTheOldestWhenAllHaveARequest(t *testing.T) {
	h := NewHTTP(func() *Server { return &Server{} })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return at }
	for i := 0; i < maxSessions; i++ {
		h.sessions[strconv.Itoa(i)] = &httpSession{used: at.Add(time.Duration(i-maxSessions) * time.Second), busy: 1}
	}
	s, _ := h.open()
	h.done(s)
	if len(h.sessions) != maxSessions || h.sessions["0"] != nil {
		t.Fatalf("%d sessions, oldest kept: %v", len(h.sessions), h.sessions["0"] != nil)
	}
}
