package refresh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	okx "github.com/tigusigalpa/okx-go"
	"github.com/tigusigalpa/okx-go/rest/market"
)

const (
	tickerOKBody  = `{"code":"0","msg":"","data":[{"instType":"SPOT","instId":"BTC-USDT","last":"43210.5","askPx":"43211","bidPx":"43210","ts":"1697000000000"}]}`
	rateLimitBody = `{"code":"50011","msg":"Too Many Requests","data":[]}`
	notFoundBody  = `{"code":"50014","msg":"not found","data":[]}`
	candlesOKBody = `{"code":"0","msg":"","data":[["1697000000000","43000.5","43100.0","42900.0","43050.0","123.4","5000000.0","5000000.0","1"]]}`
)

// mockOKX is an httptest server that scripts OKX envelope responses and
// records every request it receives. An optional gate makes the handler block
// after recording a hit, which is used to hold a refresh in flight.
type mockOKX struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	hits    int
	request []string
	resp    func(hit int) string
	gate    chan struct{}
}

func newMockOKX(t *testing.T, resp func(hit int) string) *mockOKX {
	t.Helper()
	m := &mockOKX{t: t, resp: resp}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOKX) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hits++
	hit := m.hits
	m.request = append(m.request, r.Method+" "+r.URL.RequestURI())
	body := m.resp(hit)
	gate := m.gate
	m.mu.Unlock()

	if gate != nil {
		<-gate
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func (m *mockOKX) snapshot() (int, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reqs := make([]string, len(m.request))
	copy(reqs, m.request)
	return m.hits, reqs
}

func (m *mockOKX) waitHits(want int) {
	m.t.Helper()
	require.Eventually(m.t, func() bool {
		hits, _ := m.snapshot()
		return hits >= want
	}, 2*time.Second, time.Millisecond)
}

func newRefresher(t *testing.T, baseURL string, policy RetryPolicy, fs *fakeSleep) *MarketRefresher {
	t.Helper()
	rest := okx.NewRestClient("", "", "", okx.WithBaseURL(baseURL))
	g := NewGroup(WithRetryPolicy(policy))
	if fs != nil {
		g.sleep = fs.sleep
	}
	return NewMarketRefresher(rest.Market, g)
}

func TestMarketRefresherTickerSuccessAndDecode(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return tickerOKBody })
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 1}, nil)

	tickers, err := ref.GetTicker(context.Background(), "BTC-USDT")
	require.NoError(t, err)
	require.Len(t, tickers, 1)
	assert.Equal(t, "BTC-USDT", tickers[0].InstID)
	assert.Equal(t, "43210.5", tickers[0].Last)

	hits, reqs := mock.snapshot()
	require.Equal(t, 1, hits)
	assert.Equal(t, "GET /api/v5/market/ticker?instId=BTC-USDT", reqs[0])
}

func TestMarketRefresherCandlesDecodeAndPreservesParams(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return candlesOKBody })
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 1}, nil)

	bar, limit := "1m", "100"
	candles, err := ref.GetCandles(context.Background(), "BTC-USDT", &bar, nil, nil, &limit)
	require.NoError(t, err)
	require.Len(t, candles, 1)
	assert.Equal(t, "1697000000000", candles[0].TS)
	assert.Equal(t, "43000.5", candles[0].O)
	assert.Equal(t, "43050.0", candles[0].C)
	assert.True(t, candles[0].IsConfirmed())

	_, reqs := mock.snapshot()
	require.Len(t, reqs, 1)
	assert.Equal(t, "GET /api/v5/market/candles?bar=1m&instId=BTC-USDT&limit=100", reqs[0])
}

func TestMarketRefresherConcurrentTickerSharesSingleRequest(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return tickerOKBody })
	mock.gate = make(chan struct{})
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 1}, nil)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			tickers, err := ref.GetTicker(context.Background(), "BTC-USDT")
			errs[i] = err
			if err == nil {
				require.Len(t, tickers, 1)
			}
		}()
	}

	mock.waitHits(1)
	// Give the waiters time to join before releasing the server handler.
	require.Eventually(t, func() bool {
		inFlight, waiters := ref.Group().SlotState(RequestKey(http.MethodGet, market.PathTicker, map[string]string{"instId": "BTC-USDT"}))
		return inFlight && waiters == n-1
	}, 2*time.Second, time.Millisecond)

	close(mock.gate)
	wg.Wait()

	hits, _ := mock.snapshot()
	assert.Equal(t, 1, hits, "all concurrent refreshes must share one remote request")
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestMarketRefresherDifferentInstIDsDoNotCoalesce(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return tickerOKBody })
	mock.gate = make(chan struct{})
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 1}, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = ref.GetTicker(context.Background(), "BTC-USDT") }()
	go func() { defer wg.Done(); _, _ = ref.GetTicker(context.Background(), "ETH-USDT") }()

	mock.waitHits(2)
	close(mock.gate)
	wg.Wait()

	hits, reqs := mock.snapshot()
	assert.Equal(t, 2, hits)
	assert.ElementsMatch(t, []string{
		"GET /api/v5/market/ticker?instId=BTC-USDT",
		"GET /api/v5/market/ticker?instId=ETH-USDT",
	}, reqs)
}

func TestMarketRefresherRetriesRateLimitWithIdenticalRequest(t *testing.T) {
	mock := newMockOKX(t, func(hit int) string {
		if hit <= 2 {
			return rateLimitBody
		}
		return candlesOKBody
	})
	fs := newFakeSleep()
	policy := RetryPolicy{MaxAttempts: 4, Backoffs: []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond}}
	ref := newRefresher(t, mock.server.URL, policy, fs)

	bar, limit := "1m", "100"
	candles, err := ref.GetCandles(context.Background(), "BTC-USDT", &bar, nil, nil, &limit)
	require.NoError(t, err)
	require.Len(t, candles, 1)

	hits, reqs := mock.snapshot()
	assert.Equal(t, 3, hits)
	assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, fs.snapshot())
	for _, req := range reqs {
		assert.Equal(t, "GET /api/v5/market/candles?bar=1m&instId=BTC-USDT&limit=100", req,
			"every retry must carry the same business parameters")
	}
}

func TestMarketRefresherRateLimitExhaustedIsTerminalError(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return rateLimitBody })
	fs := newFakeSleep()
	policy := RetryPolicy{MaxAttempts: 3, Backoffs: []time.Duration{time.Millisecond, 2 * time.Millisecond}}
	ref := newRefresher(t, mock.server.URL, policy, fs)

	_, err := ref.GetTicker(context.Background(), "BTC-USDT")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRefreshExhausted)
	assert.ErrorIs(t, err, okx.ErrRateLimited)
	assert.NotErrorIs(t, err, context.Canceled)

	var exhausted *RefreshExhaustedError
	require.ErrorAs(t, err, &exhausted)
	assert.Equal(t, 3, exhausted.Attempts)

	hits, reqs := mock.snapshot()
	assert.Equal(t, 3, hits)
	assert.Len(t, fs.snapshot(), 2)
	for _, req := range reqs {
		assert.Equal(t, "GET /api/v5/market/ticker?instId=BTC-USDT", req)
	}
}

func TestMarketRefresherNonRateLimitErrorIsNotRetried(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return notFoundBody })
	fs := newFakeSleep()
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 4, Backoffs: []time.Duration{time.Millisecond}}, fs)

	_, err := ref.GetTicker(context.Background(), "BTC-USDT")
	require.Error(t, err)
	assert.ErrorIs(t, err, okx.ErrNotFound)
	assert.NotErrorIs(t, err, ErrRefreshExhausted)

	hits, _ := mock.snapshot()
	assert.Equal(t, 1, hits)
	assert.Empty(t, fs.snapshot())
}

func TestMarketRefresherCancelDuringBackoffAndImmediateRetry(t *testing.T) {
	hit := 0
	mock := newMockOKX(t, func(int) string {
		hit++
		if hit == 1 {
			return rateLimitBody
		}
		return tickerOKBody
	})
	fs := newFakeSleep()
	fs.block = make(chan struct{})
	policy := RetryPolicy{MaxAttempts: 5, Backoffs: []time.Duration{time.Hour}}
	ref := newRefresher(t, mock.server.URL, policy, fs)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := ref.GetTicker(ctx, "BTC-USDT")
		done <- err
	}()

	mock.waitHits(1)
	require.Eventually(t, func() bool { return len(fs.snapshot()) == 1 }, 2*time.Second, time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrRefreshExhausted)
	case <-time.After(2 * time.Second):
		t.Fatal("canceled refresh did not return")
	}

	hits, _ := mock.snapshot()
	assert.Equal(t, 1, hits, "no new request after cancellation")

	// The same instId must be refreshable immediately with a fresh context.
	tickers, err := ref.GetTicker(context.Background(), "BTC-USDT")
	require.NoError(t, err)
	require.Len(t, tickers, 1)
	assert.Equal(t, "43210.5", tickers[0].Last)

	hits, _ = mock.snapshot()
	assert.Equal(t, 2, hits)
}

func TestMarketRefresherWaiterCancellationKeepsLeaderIntact(t *testing.T) {
	mock := newMockOKX(t, func(int) string { return tickerOKBody })
	mock.gate = make(chan struct{})
	ref := newRefresher(t, mock.server.URL, RetryPolicy{MaxAttempts: 1}, nil)

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = ref.GetTicker(context.Background(), "BTC-USDT")
	}()
	mock.waitHits(1)

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, err := ref.GetTicker(waiterCtx, "BTC-USDT")
		waiterErr <- err
	}()

	key := RequestKey(http.MethodGet, market.PathTicker, map[string]string{"instId": "BTC-USDT"})
	require.Eventually(t, func() bool {
		inFlight, waiters := ref.Group().SlotState(key)
		return inFlight && waiters == 1
	}, 2*time.Second, time.Millisecond)

	cancelWaiter()
	select {
	case err := <-waiterErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not return on cancellation")
	}

	// Leader still completes and the slot clears.
	close(mock.gate)
	select {
	case <-leaderDone:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
	hits, _ := mock.snapshot()
	assert.Equal(t, 1, hits)
}
