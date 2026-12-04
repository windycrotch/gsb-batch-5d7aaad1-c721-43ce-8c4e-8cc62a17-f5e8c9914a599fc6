package web

import (
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	loginWindow  = 15 * time.Minute
	loginMaximum = 5
)

type loginAttempt struct {
	count int
	reset time.Time
}

type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]loginAttempt
	now      func() time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		attempts: make(map[string]loginAttempt),
		now:      time.Now,
	}
}

func (l *loginLimiter) Allowed(key string) bool {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	attempt, ok := l.attempts[key]
	if !ok {
		return true
	}
	if !now.Before(attempt.reset) {
		delete(l.attempts, key)
		return true
	}
	return attempt.count < loginMaximum
}

func (l *loginLimiter) Fail(key string) {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	attempt := l.attempts[key]
	if attempt.reset.IsZero() || !now.Before(attempt.reset) {
		attempt = loginAttempt{count: 0, reset: now.Add(loginWindow)}
	}
	attempt.count++
	l.attempts[key] = attempt
}

func (l *loginLimiter) Reset(key string) {
	l.mu.Lock()
	delete(l.attempts, key)
	l.mu.Unlock()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
