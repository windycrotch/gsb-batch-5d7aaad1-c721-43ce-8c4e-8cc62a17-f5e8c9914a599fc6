package refresh

import (
	"context"
	"net/http"

	"github.com/tigusigalpa/okx-go/models"
	"github.com/tigusigalpa/okx-go/rest/market"
)

// MarketRefresher orchestrates public market-data refreshes (ticker and
// candles) for local caches: concurrent refreshes of the same instrument
// collapse into one remote call, and rate-limit responses are retried with a
// bounded backoff.
//
// It is safe for concurrent use. A single instance should be shared by all
// refresh goroutines so that single-flight coordination actually takes effect.
type MarketRefresher struct {
	client *market.Client
	group  *Group
}

// NewMarketRefresher wraps a public market client. The group may be nil, in
// which case a Group with the default retry policy is created.
func NewMarketRefresher(client *market.Client, group *Group) *MarketRefresher {
	if group == nil {
		group = NewGroup()
	}
	return &MarketRefresher{client: client, group: group}
}

// Group exposes the underlying coordination group, mainly so callers can
// construct the refresher with a custom retry policy and tests can inspect
// in-flight state.
func (m *MarketRefresher) Group() *Group {
	return m.group
}

// GetTicker refreshes the ticker for instID. Concurrent calls for the same
// instID share one remote request. The business parameter (instId) is
// identical on every retry attempt.
func (m *MarketRefresher) GetTicker(ctx context.Context, instID string) ([]models.Ticker, error) {
	params := map[string]string{"instId": instID}
	key := RequestKey(http.MethodGet, market.PathTicker, params)

	return Do(m.group, ctx, key, func(ctx context.Context) ([]models.Ticker, error) {
		return m.client.GetTicker(ctx, instID)
	})
}

// GetCandles refreshes the K-line series for instID. Concurrent calls with
// exactly the same parameters (instId, bar, after, before, limit) share one
// remote request, and every retry sends the unchanged parameters.
func (m *MarketRefresher) GetCandles(ctx context.Context, instID string, bar *string, after *string, before *string, limit *string) ([]models.Candle, error) {
	params := map[string]string{"instId": instID}
	if bar != nil {
		params["bar"] = *bar
	}
	if after != nil {
		params["after"] = *after
	}
	if before != nil {
		params["before"] = *before
	}
	if limit != nil {
		params["limit"] = *limit
	}
	key := RequestKey(http.MethodGet, market.PathCandles, params)

	return Do(m.group, ctx, key, func(ctx context.Context) ([]models.Candle, error) {
		return m.client.GetCandles(ctx, instID, bar, after, before, limit)
	})
}
