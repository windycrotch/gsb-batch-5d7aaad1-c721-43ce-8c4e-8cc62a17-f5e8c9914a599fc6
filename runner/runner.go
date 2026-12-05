// Package runner contains the resumable collection loop for historical event
// queries.
//
// The loop processes a query block range window by window. For every window it
// collects all matching logs, groups them by block and writes them out block by
// block. A block is only confirmed in the progress store once every event in
// that block has been successfully written to every configured output. On the
// next run the query resumes at the first unconfirmed block, so no block is
// written twice and none is skipped.
package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog"

	"github.com/chainbound/apollo/log"
	"github.com/chainbound/apollo/types"
)

// EventCollector fetches and decodes all events matching a query in the
// inclusive [fromBlock, toBlock] window.
//
// Implementations must honor ctx: when the run is interrupted, an in-flight
// collection should return ctx.Err() instead of blocking forever. The returned
// events MUST be ordered deterministically (block number, transaction index,
// log index) so that re-collecting a block produces identical output.
type EventCollector interface {
	CollectWindow(ctx context.Context, queryName string, fromBlock, toBlock uint64) ([]types.CallResult, error)
}

// ResultWriter persists a single decoded event through every configured output
// (stdout, CSV, Postgres). It returns an error if any output rejects the write,
// in which case the block the event belongs to must not be confirmed.
type ResultWriter interface {
	Write(queryName string, result types.CallResult) error
}

// ProgressStore is the subset of the state.Store API the runner depends on.
// Defining it as an interface keeps the runner independently testable.
type ProgressStore interface {
	// LastConfirmed returns the last block fully collected for the query, or 0
	// when nothing has been confirmed yet.
	LastConfirmed(queryKey string) uint64
	// Confirm records that block (and every block before it in the query range)
	// has been fully written out. Progress can only move forward.
	Confirm(queryKey string, block, rangeStart, rangeEnd uint64) error
	// Flush forces pending progress to durable storage.
	Flush() error
}

// HistoricalRunner drives a single historical event query to completion, with
// resumable progress.
type HistoricalRunner struct {
	collector EventCollector
	writer    ResultWriter
	store     ProgressStore
	logger    zerolog.Logger
}

// NewHistoricalRunner builds a runner from its collaborators.
func NewHistoricalRunner(collector EventCollector, writer ResultWriter, store ProgressStore) *HistoricalRunner {
	return &HistoricalRunner{
		collector: collector,
		writer:    writer,
		store:     store,
		logger:    log.NewLogger("runner"),
	}
}

// Run executes the query identified by queryKey over the inclusive
// [startBlock, endBlock] range.
//
// Semantics:
//   - Already confirmed blocks are never collected or written again.
//   - Within a block, every event is written before the block is confirmed; a
//     failed write aborts the run with the block left unconfirmed, so the block
//     is re-collected in full on the next run.
//   - Blocks without events are confirmed as well, using the window boundary,
//     so progress still advances through empty ranges.
//   - Progress is flushed after every window and on return, including after an
//     error or an interruption.
//   - A context cancellation (SIGINT/SIGTERM) finishes the block currently being
//     written, flushes progress and returns nil: it is a graceful stop, not a
//     failure.
func (r *HistoricalRunner) Run(ctx context.Context, queryKey, queryName string, startBlock, endBlock, windowSize uint64) error {
	if endBlock < startBlock {
		return fmt.Errorf("invalid range for query %q: start block %d is after end block %d", queryName, startBlock, endBlock)
	}

	if windowSize == 0 {
		return fmt.Errorf("window size must be greater than zero for query %q", queryName)
	}

	lastConfirmed := r.store.LastConfirmed(queryKey)
	if lastConfirmed > endBlock {
		// The stored range extends past this run's end; nothing new to collect.
		r.logger.Info().Str("query", queryName).Uint64("last_confirmed", lastConfirmed).Msg("query already fully collected")
		return nil
	}

	// Resume strictly after the last confirmed block.
	resumeAt := startBlock
	if lastConfirmed >= startBlock {
		resumeAt = lastConfirmed + 1
	}

	if resumeAt > endBlock {
		r.logger.Info().Str("query", queryName).Msg("nothing to do, range fully confirmed")
		return nil
	}

	r.logger.Info().
		Str("query", queryName).
		Uint64("start_block", startBlock).
		Uint64("end_block", endBlock).
		Uint64("resume_at", resumeAt).
		Msg("starting resumable historical collection")

	for windowStart := resumeAt; windowStart <= endBlock; windowStart += windowSize {
		// Stop starting new windows once an interrupt has been requested. The
		// window currently in flight (if any) is finished by processWindow.
		if err := ctx.Err(); err != nil {
			if err := r.store.Flush(); err != nil {
				return fmt.Errorf("flushing progress after interrupt for query %q: %w", queryName, err)
			}

			r.logger.Warn().Str("query", queryName).Msg("collection interrupted, progress saved")
			return nil
		}

		windowEnd := windowStart + windowSize - 1
		if windowEnd > endBlock {
			windowEnd = endBlock
		}

		if err := r.processWindow(ctx, queryKey, queryName, windowStart, windowEnd, startBlock, endBlock); err != nil {
			// Persist everything confirmed before the failure before returning.
			if flushErr := r.store.Flush(); flushErr != nil {
				r.logger.Error().Err(flushErr).Str("query", queryName).Msg("flushing progress after error")
			}

			// A canceled context means we received an interrupt: the block in
			// flight was finished before the cancellation was observed between
			// blocks, and its progress is now flushed. This is a graceful stop.
			if ctx.Err() == context.Canceled {
				r.logger.Warn().Str("query", queryName).Uint64("window_start", windowStart).Msg("collection interrupted, progress saved")
				return nil
			}

			return err
		}

		// Durably persist progress at every window boundary so that a failure
		// in a later window never forces re-collection of this one.
		if err := r.store.Flush(); err != nil {
			return fmt.Errorf("flushing progress for query %q: %w", queryName, err)
		}
	}

	if err := r.store.Flush(); err != nil {
		return fmt.Errorf("final progress flush for query %q: %w", queryName, err)
	}

	r.logger.Info().Str("query", queryName).Uint64("confirmed_through", r.store.LastConfirmed(queryKey)).Msg("query completed")
	return nil
}

// processWindow collects one window and writes it out in strict block order.
func (r *HistoricalRunner) processWindow(ctx context.Context, queryKey, queryName string, windowStart, windowEnd, rangeStart, rangeEnd uint64) error {
	// Don't even start a window when an interrupt was requested. A window
	// already in progress keeps running because the check below only applies
	// between blocks, letting the current block finish.
	if err := ctx.Err(); err != nil {
		return err
	}

	events, err := r.collector.CollectWindow(ctx, queryName, windowStart, windowEnd)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return fmt.Errorf("collecting window [%d, %d] for query %q: %w", windowStart, windowEnd, queryName, err)
	}

	// Group events by block while preserving the deterministic order returned
	// by the collector.
	blocks := groupByBlock(events)

	// Write every event of every block, in order. The block is confirmed only
	// after its last event has been written successfully. Deliberately no ctx
	// check inside this loop: once a window is being written it runs to
	// completion, so an interrupt can never leave a block half-written.
	for _, group := range blocks {
		for _, event := range group.events {
			if err := r.writer.Write(queryName, event); err != nil {
				return fmt.Errorf("writing block %d for query %q: %w", group.block, queryName, err)
			}
		}

		if err := r.store.Confirm(queryKey, group.block, rangeStart, rangeEnd); err != nil {
			return fmt.Errorf("confirming block %d for query %q: %w", group.block, queryName, err)
		}
	}

	// Empty windows still advance progress: the highest block of the window is
	// fully covered (it simply contained no matching events).
	lastWithEvents := windowStart - 1
	if len(blocks) > 0 {
		lastWithEvents = blocks[len(blocks)-1].block
	}

	if lastWithEvents < windowEnd {
		if err := r.store.Confirm(queryKey, windowEnd, rangeStart, rangeEnd); err != nil {
			return fmt.Errorf("confirming empty window through block %d for query %q: %w", windowEnd, queryName, err)
		}
	}

	return nil
}

// blockGroup holds all events belonging to a single block.
type blockGroup struct {
	block  uint64
	events []types.CallResult
}

// groupByBlock converts an ordered, block-sorted event slice into block groups.
func groupByBlock(events []types.CallResult) []blockGroup {
	groups := make([]blockGroup, 0)

	for _, event := range events {
		if len(groups) == 0 || groups[len(groups)-1].block != event.BlockNumber {
			groups = append(groups, blockGroup{block: event.BlockNumber})
		}

		groups[len(groups)-1].events = append(groups[len(groups)-1].events, event)
	}

	return groups
}
