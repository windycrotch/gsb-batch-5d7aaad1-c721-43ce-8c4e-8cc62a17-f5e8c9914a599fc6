package node

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"imece/internal/proto"
)

// Defaults of the peer API's limits. They are generous: a worker's normal
// traffic (a long-poll claim, a heartbeat every few minutes, blob ranges) is
// far below them; they stop a member, or a peer without the secret, that
// floods the node.
const (
	DefaultPeerRate   = 20  // requests a second, per member
	DefaultPeerBurst  = 200 // requests a member may send at once
	DefaultAuthFails  = 10  // failed handshakes an address may cause at once
	DefaultAuthRefill = time.Minute
)

// bucket is a token bucket: it holds up to burst tokens and gains rate tokens
// a second.
type bucket struct {
	tokens float64
	at     time.Time
}

// limiter keeps one bucket per key, at most maxKeys of them.
type limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	rate    float64
	burst   float64
	maxKeys int
	buckets map[string]*bucket
}

func newLimiter(now func() time.Time, rate float64, burst int) *limiter {
	return &limiter{now: now, rate: rate, burst: float64(burst), maxKeys: 4096, buckets: map[string]*bucket{}}
}

// fill brings the key's bucket up to now and returns it. The caller holds mu.
func (l *limiter) fill(key string) *bucket {
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			l.prune(now)
		}
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
		return b
	}
	if d := now.Sub(b.at).Seconds(); d > 0 {
		b.tokens = math.Min(l.burst, b.tokens+d*l.rate)
		b.at = now
	}
	return b
}

// prune drops the buckets that are full again (they hold no history worth
// keeping) and, if that is not enough, all of them.
func (l *limiter) prune(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) >= l.maxKeys {
		clear(l.buckets)
	}
}

// take spends a token. When there is none it returns false and how long until
// there is one.
func (l *limiter) take(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.fill(key)
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, l.wait(b)
}

// empty says whether the key has no token left, without spending one.
func (l *limiter) empty(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.fill(key)
	if b.tokens >= 1 {
		return false, 0
	}
	return true, l.wait(b)
}

func (l *limiter) wait(b *bucket) time.Duration {
	if l.rate <= 0 {
		return time.Hour
	}
	return time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// tooMany answers 429 with the seconds to wait in Retry-After.
func tooMany(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	writeJSON(w, http.StatusTooManyRequests, proto.ErrorResponse{Error: "node: too many requests"})
}
