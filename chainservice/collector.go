package chainservice

import (
	"context"
	"fmt"
	"math/big"
	"sort"

	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/generate"
	apolloTypes "github.com/chainbound/apollo/types"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// HistoricalEventCollector implements runner.EventCollector on top of the
// chain service's RPC client. It fetches the logs for one block window, decodes
// them and returns them in a deterministic order so that re-collecting a block
// always yields the exact same event sequence.
type HistoricalEventCollector struct {
	service *ChainService
	query   *dsl.QuerySchema
}

// NewHistoricalEventCollector wires a collector to the chain service and the
// query definition it should collect.
func NewHistoricalEventCollector(service *ChainService, query *dsl.QuerySchema) *HistoricalEventCollector {
	return &HistoricalEventCollector{service: service, query: query}
}

// CollectWindow fetches and decodes every event matching the query in the
// inclusive [fromBlock, toBlock] window. The returned results are sorted by
// (block number, transaction index, log index) and never contain errors: any
// fetch or decode failure aborts the whole window with an error, because a
// partially decoded window could not be confirmed safely.
func (h *HistoricalEventCollector) CollectWindow(ctx context.Context, queryName string, fromBlock, toBlock uint64) ([]apolloTypes.CallResult, error) {
	if h.query.HasGlobalEvents() {
		return h.collectGlobalEvents(ctx, fromBlock, toBlock)
	}

	return h.collectContractEvents(ctx, fromBlock, toBlock)
}

// collectContractEvents handles queries with contract-scoped event blocks.
func (h *HistoricalEventCollector) collectContractEvents(ctx context.Context, fromBlock, toBlock uint64) ([]apolloTypes.CallResult, error) {
	var (
		allLogs   []types.Log
		rlClient  = h.service.clients[h.query.Chain]
		eventMeta = make(map[eventMetaKey]*eventMetaEntry)
	)

	for _, cs := range h.query.ContractSchemas {
		for _, event := range cs.Events {
			h.service.logger.Debug().
				Str("contract", cs.Address().String()).
				Str("event", event.Name()).
				Uint64("from_block", fromBlock).
				Uint64("to_block", toBlock).
				Msg("filtering contract events")

			topic, err := generate.GetTopic(event.Name(), cs.Abi)
			if err != nil {
				return nil, fmt.Errorf("generating topic id: %w", err)
			}

			indexedEvents := buildIndexedEvents(cs.Abi.Events[event.Name()], event.Outputs())

			logs, err := rlClient.SmartFilterLogs(
				ctx,
				[]common.Address{cs.Address()},
				[][]common.Hash{{topic}},
				big.NewInt(int64(fromBlock)),
				big.NewInt(int64(toBlock)),
			)
			if err != nil {
				return nil, fmt.Errorf("getting logs from node: %w", err)
			}

			for i := range logs {
				l := logs[i]
				allLogs = append(allLogs, l)
				// The emitting address is part of the key: two contracts can
				// each emit a log in the same transaction, and without the
				// address their entries would overwrite each other.
				eventMeta[eventMetaKeyOf(l)] = &eventMetaEntry{
					abi:           cs.Abi,
					event:         event,
					indexedEvents: indexedEvents,
					identifier:    cs.Address().String(),
				}
			}
		}
	}

	return h.decodeLogs(ctx, allLogs, eventMeta)
}

// collectGlobalEvents handles chain-wide (top-level) event queries.
func (h *HistoricalEventCollector) collectGlobalEvents(ctx context.Context, fromBlock, toBlock uint64) ([]apolloTypes.CallResult, error) {
	var (
		allLogs   []types.Log
		rlClient  = h.service.clients[h.query.Chain]
		eventMeta = make(map[eventMetaKey]*eventMetaEntry)
	)

	for _, event := range h.query.EventSchemas {
		h.service.logger.Debug().
			Str("event", event.Name()).
			Uint64("from_block", fromBlock).
			Uint64("to_block", toBlock).
			Msg("filtering global events")

		topic, err := generate.GetTopic(event.Name(), event.Abi)
		if err != nil {
			return nil, fmt.Errorf("generating topic id: %w", err)
		}

		indexedEvents := buildIndexedEvents(event.Abi.Events[event.Name()], event.Outputs())

		logs, err := rlClient.SmartFilterLogs(
			ctx,
			nil,
			[][]common.Hash{{topic}},
			big.NewInt(int64(fromBlock)),
			big.NewInt(int64(toBlock)),
		)
		if err != nil {
			return nil, fmt.Errorf("getting logs from node: %w", err)
		}

		for i := range logs {
			l := logs[i]
			allLogs = append(allLogs, l)
			// Two global event definitions can technically match the same log
			// only when their topic hashes collide; keep the first definition.
			key := eventMetaKeyOf(l)
			if _, exists := eventMeta[key]; !exists {
				eventMeta[key] = &eventMetaEntry{
					abi:           event.Abi,
					event:         event,
					indexedEvents: indexedEvents,
					identifier:    event.OutputName(),
				}
			}
		}
	}

	return h.decodeLogs(ctx, allLogs, eventMeta)
}

// eventMetaEntry stores everything needed to decode a log once it has been
// fetched.
type eventMetaEntry struct {
	abi           abi.ABI
	event         *dsl.EventSchema
	indexedEvents map[string]int
	identifier    string
}

// sortLogs orders logs deterministically by (block number, transaction index,
// log index). Re-collecting a block always yields the same sequence, which is
// what makes a re-run produce identical output to the first successful run.
func sortLogs(logs []types.Log) {
	sort.Slice(logs, func(i, j int) bool {
		if logs[i].BlockNumber != logs[j].BlockNumber {
			return logs[i].BlockNumber < logs[j].BlockNumber
		}
		if logs[i].TxIndex != logs[j].TxIndex {
			return logs[i].TxIndex < logs[j].TxIndex
		}
		return logs[i].Index < logs[j].Index
	})
}

// decodeLogs turns raw logs into CallResults in a deterministic order. Logs are
// sorted first, because the same event may be fetched through different topic
// queries and the node does not guarantee global order. Each log is decoded
// serially: method calls attached to events are network requests, and keeping
// them in order makes the output of a re-collected block identical to the first
// collection.
func (h *HistoricalEventCollector) decodeLogs(ctx context.Context, logs []types.Log, eventMeta map[eventMetaKey]*eventMetaEntry) ([]apolloTypes.CallResult, error) {
	sortLogs(logs)

	results := make([]apolloTypes.CallResult, 0, len(logs))

	for _, l := range logs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		meta, ok := eventMeta[eventMetaKeyOf(l)]
		if !ok {
			return nil, fmt.Errorf("internal error: no event metadata for log at block %d index %d", l.BlockNumber, l.Index)
		}

		// HandleLog rejects empty-data / malformed logs by returning nil, which
		// means the log does not represent a recordable event.
		result, err := h.service.HandleLog(l, h.query.Chain, meta.identifier, meta.abi, meta.event, meta.indexedEvents)
		if err != nil {
			return nil, fmt.Errorf("handling log: %w", err)
		}

		if result == nil {
			continue
		}

		result.LogIndex = l.Index

		// Run any methods attached to the event (e.g. an extra contract call at
		// the event block plus an offset) and merge their outputs in.
		for _, method := range meta.event.Methods {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			h.service.logger.Trace().Int64("block_offset", method.BlockOffset).Str("chain", string(h.query.Chain)).Msg("calling method at event")
			callResult, err := h.service.callMethod(h.query.Chain, l.Address, meta.abi, method, big.NewInt(int64(l.BlockNumber)+method.BlockOffset))
			if err != nil {
				return nil, fmt.Errorf("calling method on event: %w", err)
			}

			result = aggregateCallResults(result, callResult)
		}

		if h.query.HasGlobalEvents() {
			result.Type = apolloTypes.GlobalEvent
		} else {
			result.Type = apolloTypes.Event
		}
		result.QueryName = h.query.Name

		results = append(results, *result)
	}

	return results, nil
}

// buildIndexedEvents collects the topic positions for the indexed event inputs
// that the query actually records.
func buildIndexedEvents(abiEvent abi.Event, outputs []string) map[string]int {
	indexedEvents := make(map[string]int)
	for i, arg := range abiEvent.Inputs {
		if arg.Indexed {
			for _, o := range outputs {
				if arg.Name == o {
					// Topic 0 is the event signature hash, indexed inputs start at 1.
					indexedEvents[arg.Name] = i + 1
				}
			}
		}
	}

	return indexedEvents
}

// eventMetaKey identifies a single log together with the contract that emitted
// it. Block number is required because the same (transaction, log index) pair
// can recur across blocks, and the emitting address distinguishes logs from
// different contracts inside one transaction.
type eventMetaKey struct {
	block   uint64
	txHash  common.Hash
	index   uint
	address common.Address
}

func eventMetaKeyOf(l types.Log) eventMetaKey {
	return eventMetaKey{
		block:   l.BlockNumber,
		txHash:  l.TxHash,
		index:   l.Index,
		address: l.Address,
	}
}
