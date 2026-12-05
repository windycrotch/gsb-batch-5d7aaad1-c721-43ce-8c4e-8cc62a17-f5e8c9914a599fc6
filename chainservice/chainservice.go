package chainservice

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/chainbound/apollo/bindings/erc20"
	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/log"
	apolloTypes "github.com/chainbound/apollo/types"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/rs/zerolog"
	"go.uber.org/ratelimit"
)

type ChainService struct {
	logger zerolog.Logger

	// clients is a map that keeps a CachedClient per chain
	clients map[apolloTypes.Chain]*CachedClient
	// blockDaters is a map that keeps a BlockDater per chain
	blockDaters map[apolloTypes.Chain]BlockDater

	// actionsPerSecond defines how many atomic actions can be executed per second.
	// It acts as an internal rate-limiter and can be set with the --rate-limit option.
	actionsPerSecond int
	// rateLimiter is the actual rate limiter which uses actionsPerSecond. Every time an atomic that contains
	// network requests is started, we call rateLimiter.Take(), which will block if the bucket is full.
	rateLimiter ratelimit.Limiter

	// rpcs is a map from a chain to an api url.
	rpcs map[apolloTypes.Chain]string

	// defaultTimeout is the default timeout after which any network request
	// that the chainservice makes will time out.
	defaultTimeout time.Duration

	// startTime is populated when chainservice.Start is called. Used by metrics.
	startTime time.Time

	// processingTime is populated when the schema is completed.
	processingTime time.Duration

	logParts int
}

func NewChainService(defaultTimeout time.Duration, actionsPerSecond, logParts int, rpcs map[apolloTypes.Chain]string) *ChainService {
	return &ChainService{
		defaultTimeout:   defaultTimeout,
		actionsPerSecond: actionsPerSecond,
		rpcs:             rpcs,
		clients:          make(map[apolloTypes.Chain]*CachedClient),
		blockDaters:      make(map[apolloTypes.Chain]BlockDater),
		rateLimiter:      ratelimit.New(actionsPerSecond),
		logger:           log.NewLogger("chainservice"),
		logParts:         logParts,
	}
}

// Connect will create a CachedClient and a BlockDater for the given chain
// and store them in the maps.
func (c *ChainService) Connect(ctx context.Context, chain apolloTypes.Chain) (*ChainService, error) {
	client, err := ethclient.DialContext(ctx, c.rpcs[chain])
	if err != nil {
		return nil, fmt.Errorf("Connect: %w", err)
	}

	c.logger.Debug().Str("rpc", c.rpcs[chain]).Msg("connected to rpc")

	c.clients[chain] = NewCachedClient(client, c.logParts)
	c.blockDaters[chain] = NewBlockDater(client)
	return c, nil
}

// ConnectClient makes sure a client and block dater exist for the chain. It is
// a no-op when a connection has already been established, so multiple queries
// on the same chain share a single client.
func (c *ChainService) ConnectClient(ctx context.Context, chain apolloTypes.Chain) error {
	if _, ok := c.clients[chain]; ok {
		return nil
	}

	_, err := c.Connect(ctx, chain)
	return err
}

// RunLegacy keeps the channel based execution for query types that are not
// covered by the resumable historical event runner: contract method queries
// and every realtime query. It blocks until the queries finish and closes out
// when done. The caller is responsible for draining and writing the results.
func (c *ChainService) RunLegacy(
	ctx context.Context,
	schema *dsl.DynamicSchema,
	opts apolloTypes.ApolloOpts,
	jobs []LegacyJob,
	out chan<- apolloTypes.CallResult,
) {
	queryChannels := make(map[string]chan apolloTypes.CallResult, len(jobs))
	c.startTime = time.Now()

	c.logger.Info().Msgf("running %d legacy queries", len(jobs))

	for _, job := range jobs {
		query := job.Query
		queryKey := fmt.Sprintf("%d-%s", job.Index, query.Name)
		ch := c.handleQuery(query, opts)
		queryChannels[queryKey] = ch
	}

	// Keep looping until all query channels are expired.
	for len(queryChannels) > 0 {
		for query, ch := range queryChannels {
			select {
			case msg, ok := <-ch:
				// If there are no more messages, remove this query channel and proceed
				if !ok {
					c.logger.Debug().Str("query", query).Msg("query completed")
					delete(queryChannels, query)
					continue
				}

				out <- msg
			default:
			}
		}
	}

	c.processingTime = time.Since(c.startTime)
	close(out)
}

// LegacyJob pairs a query with its schema index for the legacy execution path.
type LegacyJob struct {
	Index int
	Query *dsl.QuerySchema
}

// handleQuery is a non-blocking function that handles an individual query. It returns a channel
// on which the results are sent.
func (c ChainService) handleQuery(query *dsl.QuerySchema, opts apolloTypes.ApolloOpts) chan apolloTypes.CallResult {
	blocks := make(chan *big.Int)
	out := make(chan apolloTypes.CallResult)
	c.logger.Debug().Str("query", query.Name).Msg("starting query")

	switch {
	// CONTRACT METHODS
	case query.HasContractMethods():
		go c.RunMethodCaller(query, opts.Realtime, blocks, out)

		// Start main program loop
		if opts.Realtime {
			go func() {
				for {
					blocks <- nil
					time.Sleep(time.Duration(query.BlockInterval) * time.Second)
				}
			}()
		} else {
			c.logger.Debug().Str("query", query.Name).Msg("running in historical mode")
			go func() {
				for i := query.StartBlock; i < query.EndBlock; i += query.BlockInterval {
					blocks <- big.NewInt(i)
				}
				close(blocks)
			}()
		}

	// GLOBAL EVENTS
	case query.HasGlobalEvents():
		c.logger.Debug().Msg("global events")
		if opts.Realtime {
			go func() {
				c.ListenForGlobalEvents(query, out)
			}()
		} else {
			go func() {
				c.FilterGlobalEvents(query, big.NewInt(query.StartBlock), big.NewInt(query.EndBlock), out)
			}()
		}

	// CONTRACT EVENTS
	case query.HasContractEvents():
		c.logger.Debug().Msg("contract events")
		if opts.Realtime {
			go func() {
				c.ListenForEvents(query, out)
			}()
		} else {
			go func() {
				c.FilterEvents(query, big.NewInt(query.StartBlock), big.NewInt(query.EndBlock), out)
			}()
		}
	}

	return out
}

func (c ChainService) BlockByTimestamp(ctx context.Context, chain apolloTypes.Chain, timestamp int64) (int64, error) {
	blockDater := c.blockDaters[chain]
	c.logger.Info().Int64("timestamp", timestamp).Msg("finding block number")
	n, err := blockDater.BlockNumberByTimestamp(ctx, timestamp)
	if err != nil {
		return 0, err
	}

	c.logger.Info().Int64("timestamp", timestamp).Int64("block_number", n).Msg("blocknumber found")
	return n, nil
}

func (c ChainService) SecondsToBlockInterval(ctx context.Context, chain apolloTypes.Chain, seconds int64) (int64, error) {
	blockDater := c.blockDaters[chain]
	c.logger.Info().Int64("seconds", seconds).Msg("converting seconds to block interval")
	n, err := blockDater.SecondsToBlockInterval(ctx, seconds)
	if err != nil {
		return 0, err
	}

	c.logger.Info().Int64("seconds", seconds).Int64("blocks", n).Msg("set block interval")
	return n, nil
}

func (c ChainService) Balance(chain apolloTypes.Chain, address common.Address, block *big.Int) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rawInt, err := c.clients[chain].client.BalanceAt(ctx, address, block)
	if err != nil {
		return 0, err
	}

	raw := new(big.Float).SetInt(rawInt)

	decimals := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

	parsed, _ := raw.Quo(raw, new(big.Float).SetInt(decimals)).Float64()

	return parsed, nil
}

func (c ChainService) TokenBalance(chain apolloTypes.Chain, address, tokenAddress common.Address, block *big.Int) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := c.clients[chain].client

	tokenCaller, err := erc20.NewErc20Caller(tokenAddress, client)
	if err != nil {
		return 0, fmt.Errorf("creating erc20 caller: %w", err)
	}

	opts := &bind.CallOpts{Context: ctx, BlockNumber: block}
	rawDecimals, err := tokenCaller.Decimals(opts)
	// rawInt, err := .BalanceAt(ctx, address, block)
	if err != nil {
		return 0, fmt.Errorf("reading erc20 decimals (block: %d): %w", block, err)
	}

	rawInt, err := tokenCaller.BalanceOf(opts, address)
	if err != nil {
		return 0, fmt.Errorf("reading erc20 balanceOf (block: %d): %w", block, err)
	}

	raw := new(big.Float).SetInt(rawInt)

	decimals := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(rawDecimals)), nil)

	parsed, _ := raw.Quo(raw, new(big.Float).SetInt(decimals)).Float64()

	return parsed, nil
}

func (c ChainService) DumpMetrics() {
	for chain, client := range c.clients {
		c.logger.Info().Str("chain", string(chain)).Msgf("contract_calls: %d requests", client.contractCallRequests)
		c.logger.Info().Str("chain", string(chain)).Msgf("header_by_number: %d requests", client.headerByNumberRequests)
		c.logger.Info().Str("chain", string(chain)).Msgf("subscribe_logs: %d requests", client.subscribeRequests)
		c.logger.Info().Str("chain", string(chain)).Msgf("filter_logs: %d requests", client.filterRequests)
		c.logger.Info().Str("chain", string(chain)).Msgf("cache_hits: %d requests", client.cacheHits)

		if c.processingTime == 0 {
			c.logger.Info().Str("chain", string(chain)).Msgf("processing_time: %s", time.Since(c.startTime))
		} else {
			c.logger.Info().Str("chain", string(chain)).Msgf("processing_time: %s", c.processingTime)
		}
	}
}
