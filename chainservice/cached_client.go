package chainservice

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/chainbound/apollo/log"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	lru "github.com/hashicorp/golang-lru"
	"github.com/rs/zerolog"
)

type CachedClient struct {
	// client is the internal ethclient.Client
	client *ethclient.Client

	// internal stats
	contractCallRequests   uint64
	headerByNumberRequests uint64
	subscribeRequests      uint64
	filterRequests         uint64

	logParts int

	logger zerolog.Logger

	// We use a cache here for caching requests.
	// This could save us a lot of calls for requests
	// like erc20.decimals(), erc20.name(), or other
	// immutable values.
	cache       *lru.Cache
	headerCache *lru.Cache

	// total cache hits
	cacheHits int64
}

func NewCachedClient(client *ethclient.Client, logParts int) *CachedClient {
	cache, _ := lru.New(8192)
	hc, _ := lru.New(8192)
	return &CachedClient{
		client:      client,
		cache:       cache,
		headerCache: hc,
		logger:      log.NewLogger("smart_client"),
		logParts:    logParts,
	}
}

// genCallKey will generate a unique key per contract call. If the call
// returns an immutable value, like ERC20 metadata, the key will be the
// contract address. Otherwise it will be a combination of contract
// address, calldata and blocknumber.
func genCallKey(msg ethereum.CallMsg, blockNumber *big.Int) string {
	hex := common.Bytes2Hex(msg.Data)
	if hex == "313ce567" {
		return msg.To.String() + hex
	}

	if hex == "95d89b41" {
		return msg.To.String() + hex
	}

	return msg.To.String() + string(msg.Data) + blockNumber.String()
}

func (c *CachedClient) CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	key := genCallKey(msg, blockNumber)
	if data, ok := c.cache.Get(key); ok {
		c.logger.Trace().Str("to", msg.To.String()).Str("data", string(data.([]byte))).Msg("cache hit")
		c.cacheHits++
		return data.([]byte), nil
	}

	c.contractCallRequests++

	data, err := c.client.CallContract(ctx, msg, blockNumber)
	if err != nil {
		return nil, err
	}

	// Cache the request
	c.cache.Add(key, data)

	return data, nil
}

func (c *CachedClient) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if number != nil {
		if header, ok := c.headerCache.Get(number.Int64()); ok {
			c.cacheHits++
			return header.(*types.Header), nil
		}
	}

	c.headerByNumberRequests++

	header, err := c.client.HeaderByNumber(ctx, number)
	if err != nil {
		return nil, err
	}

	c.headerCache.Add(header.Number.Int64(), header)

	return header, nil
}

func (c *CachedClient) SubscribeFilterLogs(ctx context.Context, query ethereum.FilterQuery, ch chan<- types.Log) (ethereum.Subscription, error) {
	c.subscribeRequests++

	return c.client.SubscribeFilterLogs(ctx, query, ch)
}

func (c *CachedClient) FilterLogs(ctx context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	c.filterRequests++

	return c.client.FilterLogs(ctx, query)
}

// SmartFilterLogs splits up the inclusive [fromBlock, toBlock] range in equally
// large parts. It will try to get all the logs for the parts, but if one fails
// because the response was too large, it will split them up in smaller parts
// and do the same thing.
//
// The passed context is honored: when it is canceled (e.g. the process received
// an interrupt signal) in-flight requests are aborted and the context error is
// returned, instead of retrying forever.
//
// NOTE: this is done serially, because when doing it concurrently on an Erigon
// archive node for a lot of events, my (big) machine almost crashed. A reasonable
// improvement we can make here is to use a small amount of concurrency,
// e.g. 2 - 4 concurrent `eth_getLogs` requests. If this fails (context timeouts),
// we can both increase the block range (parts) and decrease the number of
// concurrent requests.
// blockRange is an inclusive [from, to] interval of block numbers.
type blockRange struct {
	from int64
	to   int64
}

// splitBlockRange partitions the inclusive [from, to] range into at most parts
// contiguous, non-overlapping, gap-free sub-ranges. Every block number from
// `from` through `to` appears in exactly one sub-range, which is what prevents
// both duplicate fetches and missing blocks at window boundaries.
func splitBlockRange(from, to, parts int64) []blockRange {
	if to < from || parts <= 0 {
		return nil
	}

	// The span counts block numbers, not the distance: n blocks span n+1 numbers.
	chunk := (to-from)/parts + 1
	ranges := make([]blockRange, 0, parts)

	for i := from; i <= to; i += chunk {
		end := i + chunk - 1
		if end > to {
			end = to
		}

		ranges = append(ranges, blockRange{from: i, to: end})
	}

	return ranges
}

func (c *CachedClient) SmartFilterLogs(ctx context.Context, addresses []common.Address, topics [][]common.Hash, fromBlock, toBlock *big.Int) ([]types.Log, error) {
	var logs []types.Log

	parts := int64(c.logParts)
	from := fromBlock.Int64()
	to := toBlock.Int64()

	retry := func(parts int64) ([]types.Log, error) {
		// Build the inclusive block ranges first so the splitting rule is
		// explicit and testable on its own.
		for _, r := range splitBlockRange(from, to, parts) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			reqCtx, cancel := context.WithTimeout(ctx, time.Second*30)
			res, err := c.FilterLogs(reqCtx, ethereum.FilterQuery{
				Addresses: addresses,
				Topics:    topics,
				FromBlock: big.NewInt(r.from),
				ToBlock:   big.NewInt(r.to),
			})
			cancel()

			c.logger.Debug().Int("n_logs", len(res)).Str("range", fmt.Sprintf("[%d,%d]", r.from, r.to)).Msg("got logs")

			if err != nil {
				return nil, err
			}

			logs = append(logs, res...)
		}

		return logs, nil
	}

	// Keep looping until we get a result. That's the only time this loop will break,
	// otherwise it will just keep retrying by increasing the parts. A canceled
	// context breaks out immediately.
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		c.logger.Debug().Int64("parts", parts).Msg("smart filter logs")
		logs, err := retry(parts)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}

			c.logger.Debug().Msg(err.Error())
			parts *= 2

			c.logger.Debug().Msg("failed, retrying")

			continue
		}

		return logs, nil
	}
}
