package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goplease-game/game-server/ds"
)

const (
	matchesPath = "/api/gs/matches/"

	defaultQueueSize    = 256
	defaultMaxAttempts  = 8
	defaultBaseDelay    = time.Second
	defaultMaxDelay     = time.Minute
	defaultDrainTimeout = 10 * time.Second
	requestTimeout      = 10 * time.Second
	maxErrorBodyBytes   = 1024
)

var (
	// errPermanent marks a failure that retrying won't fix (e.g. a 4xx response).
	errPermanent = errors.New("permanent failure")
	errBadStatus = errors.New("unexpected response status")
	errClosed    = errors.New("reporter is closed")
	errQueueFull = errors.New("queue is full")
	errDraining  = errors.New("reporter is draining")
)

// Reporter sends match reports to the content server in the background,
// retrying on network errors, 429 and 5xx responses. The arena ID is used
// as an idempotency key: Report called several times for the same match
// queues the report only once, so the content server receives at most one
// valid report per match no matter how many times the match finalization
// runs.
//
// A Reporter created without a base URL is disabled: Report only logs.
type Reporter struct {
	url   string
	token string
	http  *http.Client

	mu     sync.Mutex // guards queue against sends after Close
	closed bool
	queue  chan MatchReport
	done   chan struct{}

	// seen holds the arena IDs of reports that are queued, in flight or
	// retrying. An ID is added on the first Report call and removed only
	// after the report is delivered or given up, which dedupes both
	// back-to-back and concurrent finalizations of the same match.
	seen map[ds.ID]struct{}

	// baseCtx is only cancelled when the whole reporter is discarded.
	// Requests and retry waits are normally bound to workCtx, whose
	// cancellation marks the start of the shutdown drain.
	baseCtx  context.Context //nolint:containedctx
	baseStop context.CancelFunc

	stopMu        sync.Mutex
	workCtx       context.Context //nolint:containedctx
	workStop      context.CancelFunc
	drainDeadline time.Time

	maxAttempts  int
	baseDelay    time.Duration
	maxDelay     time.Duration
	drainTimeout time.Duration
}

// Option configures a Reporter.
type Option func(*Reporter)

// WithRetry overrides the retry policy.
func WithRetry(maxAttempts int, baseDelay, maxDelay time.Duration) Option {
	return func(r *Reporter) {
		r.maxAttempts = maxAttempts
		r.baseDelay = baseDelay
		r.maxDelay = maxDelay
	}
}

// WithDrainTimeout overrides the drain deadline used when Close is called
// with a context that carries no deadline of its own.
func WithDrainTimeout(d time.Duration) Option {
	return func(r *Reporter) {
		r.drainTimeout = d
	}
}

// WithHTTPClient overrides the HTTP client.
func WithHTTPClient(c *http.Client) Option {
	return func(r *Reporter) {
		r.http = c
	}
}

// NewReporter creates a Reporter for the content server at baseURL
// (e.g. "http://localhost:8080") and starts its worker. An empty baseURL
// disables reporting.
func NewReporter(baseURL, token string, opts ...Option) *Reporter {
	baseCtx, baseStop := context.WithCancel(context.Background())
	workCtx, workStop := context.WithCancel(baseCtx)

	r := &Reporter{
		token:        token,
		http:         &http.Client{Timeout: requestTimeout},
		queue:        make(chan MatchReport, defaultQueueSize),
		done:         make(chan struct{}),
		seen:         make(map[ds.ID]struct{}),
		baseCtx:      baseCtx,
		baseStop:     baseStop,
		workCtx:      workCtx,
		workStop:     workStop,
		maxAttempts:  defaultMaxAttempts,
		baseDelay:    defaultBaseDelay,
		maxDelay:     defaultMaxDelay,
		drainTimeout: defaultDrainTimeout,
	}
	if baseURL != "" {
		r.url = strings.TrimRight(baseURL, "/") + matchesPath
	}

	for _, opt := range opts {
		opt(r)
	}
	if r.maxAttempts < 1 {
		r.maxAttempts = 1
	}
	if r.drainTimeout <= 0 {
		r.drainTimeout = defaultDrainTimeout
	}

	if r.url == "" {
		log.Printf("[report] content server URL is not set, match reports are disabled")
		r.baseStop()
		close(r.done)
		return r
	}
	if r.token == "" {
		log.Printf("[report] content server token is not set, reports will be rejected")
	}

	go r.run()
	return r
}

// Report queues a match report for sending. It never blocks and is safe for
// concurrent use. Reports sharing an arena ID are deduped: only the first
// one is queued while it has not been delivered or given up, so one match
// produces at most one accepted report on the content server. If the queue
// is full, the report is dropped and logged with its full body so it can be
// resent by hand.
func (r *Reporter) Report(m MatchReport) {
	if r.url == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		r.drop(m, errClosed)
		return
	}

	key := m.ID
	if _, dup := r.seen[key]; dup {
		log.Printf("[report] match %s: finalization already queued, duplicate ignored", m.ID)
		return
	}

	select {
	case r.queue <- m:
		r.seen[key] = struct{}{}
	default:
		r.drop(m, errQueueFull)
	}
}

// Close stops accepting reports and drains the queue: queued and in-flight
// reports keep being sent, with retries, until ctx is done. Retry waits are
// interrupted as soon as draining starts, instead of running to the end of
// the backoff. Whatever is still undelivered when the deadline passes is
// logged with its full body for manual resending. Close is idempotent.
func (r *Reporter) Close(ctx context.Context) {
	if r.url == "" {
		return
	}

	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	r.mu.Unlock()

	r.stopMu.Lock()
	if r.drainDeadline.IsZero() {
		if dl, ok := ctx.Deadline(); ok {
			r.drainDeadline = dl
		} else {
			r.drainDeadline = time.Now().Add(r.drainTimeout)
		}
		// Interrupt retry waits immediately; in-flight HTTP requests run
		// under their own per-request timeout and are left to finish.
		r.workStop()
	}
	r.stopMu.Unlock()

	select {
	case <-r.done:
	case <-ctx.Done():
		r.baseStop()
		<-r.done
	}
	r.baseStop()
}

func (r *Reporter) run() {
	defer close(r.done)

	for m := range r.queue {
		err := r.sendWithRetry(m)
		// The ID stays marked until delivery or final failure, so a
		// concurrent re-finalization of the same match cannot enqueue a
		// second copy while the first one is still being retried.
		r.mu.Lock()
		delete(r.seen, m.ID)
		r.mu.Unlock()

		if err != nil {
			r.drop(m, err)
			continue
		}
		log.Printf("[report] match %s reported", m.ID)
	}
}

func (r *Reporter) sendWithRetry(m MatchReport) error {
	body, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	delay := r.baseDelay
	for attempt := 1; ; attempt++ {
		err = r.send(body)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errPermanent):
			// 4xx other than 429: retrying cannot help.
			return err
		case attempt >= r.maxAttempts:
			return fmt.Errorf("gave up after %d attempts: %w", attempt, err)
		}

		log.Printf("[report] match %s: attempt %d failed, retrying in %s: %v", m.ID, attempt, delay, err)

		if !r.waitRetry(delay) {
			// Draining: skip the remaining backoff and retry at once while
			// the drain deadline still allows another attempt.
			if r.drainTimedOut() {
				return fmt.Errorf("%w: %v", errDraining, err)
			}
		}

		delay = min(delay*2, r.maxDelay)
	}
}

// waitRetry waits for the backoff to elapse. It returns true when the wait
// completed normally and false when shutdown interrupted it. During the
// drain the wait is skipped entirely, so the drain deadline is not spent
// sleeping.
func (r *Reporter) waitRetry(delay time.Duration) bool {
	r.stopMu.Lock()
	draining := r.workCtx.Err() != nil
	r.stopMu.Unlock()
	if draining {
		return false
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-r.workCtx.Done():
		return false
	}
}

// drainTimedOut reports whether the shutdown drain deadline has passed.
// Outside of a drain it is always false.
func (r *Reporter) drainTimedOut() bool {
	r.stopMu.Lock()
	defer r.stopMu.Unlock()
	return !r.drainDeadline.IsZero() && time.Now().After(r.drainDeadline)
}

func (r *Reporter) send(body []byte) error {
	// Requests are bound to baseCtx, not workCtx: the shutdown signal
	// interrupts retry waits, while an in-flight request is allowed to
	// finish. baseCtx is only cancelled once the drain deadline passes.
	ctx, cancel := context.WithTimeout(r.baseCtx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("new request: %w: %w", errPermanent, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)

	resp, err := r.http.Do(req) //nolint:gosec // the URL comes from the server config, not from user input
	if err != nil {
		// A cancelled base context means the process is leaving for good,
		// not that the content server failed: do not turn it into a retry.
		if r.baseCtx.Err() != nil {
			return fmt.Errorf("%w: %w", errDraining, err)
		}
		return fmt.Errorf("post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	err = fmt.Errorf("%w %d: %s", errBadStatus, resp.StatusCode, bytes.TrimSpace(msg))

	// 429 (rate limited) and 5xx (server-side failure) are transient.
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests {
		return err
	}

	// Any other 4xx rejects the report itself and will never succeed.
	return fmt.Errorf("%w: %w", errPermanent, err)
}

// drop logs a report that could not be delivered, with its full body,
// so that it can be resent manually.
func (r *Reporter) drop(m MatchReport, reason error) {
	body, err := json.Marshal(m)
	if err != nil {
		log.Printf("[report] match %s NOT reported: %v; marshal report: %v", m.ID, reason, err)
		return
	}
	log.Printf("[report] match %s NOT reported: %v; report: %s", m.ID, reason, body)
}
