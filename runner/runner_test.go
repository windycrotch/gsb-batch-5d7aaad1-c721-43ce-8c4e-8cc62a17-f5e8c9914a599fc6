package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/chainbound/apollo/state"
	"github.com/chainbound/apollo/types"
)

// --- Mocks -----------------------------------------------------------------

type collectorCall struct {
	from, to uint64
}

type mockCollector struct {
	mu    sync.Mutex
	calls []collectorCall
	// eventsByBlock maps a block number to the events it contains. The
	// collector returns every event in the requested window.
	eventsByBlock map[uint64][]types.CallResult
	// failWindow makes the collector return err for the window starting at
	// the given block.
	failWindow map[uint64]error
	// blockUntilCancel, when non-nil, is signaled once the collector enters a
	// blocked call and the call only returns when the context is canceled.
	blockUntilCancel chan struct{}
}

func (m *mockCollector) CollectWindow(ctx context.Context, queryName string, fromBlock, toBlock uint64) ([]types.CallResult, error) {
	// Honor cancellation like a real RPC-backed collector: never collect a new
	// window after an interrupt.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.calls = append(m.calls, collectorCall{fromBlock, toBlock})

	if err, ok := m.failWindow[fromBlock]; ok {
		m.mu.Unlock()
		return nil, err
	}
	m.mu.Unlock()

	if m.blockUntilCancel != nil {
		select {
		case m.blockUntilCancel <- struct{}{}:
		default:
		}

		<-ctx.Done()
		return nil, ctx.Err()
	}

	var out []types.CallResult
	for b := fromBlock; b <= toBlock; b++ {
		out = append(out, m.eventsByBlock[b]...)
	}

	return out, nil
}

func (m *mockCollector) windowCalls() []collectorCall {
	m.mu.Lock()
	defer m.mu.Unlock()

	cp := make([]collectorCall, len(m.calls))
	copy(cp, m.calls)

	return cp
}

type mockWriter struct {
	mu          sync.Mutex
	written     []types.CallResult
	failAtBlock uint64 // 0 means never fail
	failErr     error
	// onWrite, when set, runs while holding no lock after each successful write.
	onWrite func(result types.CallResult)
}

func (w *mockWriter) Write(queryName string, result types.CallResult) error {
	w.mu.Lock()
	if w.failAtBlock != 0 && result.BlockNumber == w.failAtBlock && w.failErr != nil {
		err := w.failErr
		w.mu.Unlock()
		return err
	}

	w.written = append(w.written, result)
	cb := w.onWrite
	w.mu.Unlock()

	if cb != nil {
		cb(result)
	}

	return nil
}

func (w *mockWriter) blocks() []uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()

	var blocks []uint64
	for _, r := range w.written {
		blocks = append(blocks, r.BlockNumber)
	}

	return blocks
}

func (w *mockWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return len(w.written)
}

// fakeStore is an in-memory ProgressStore that enforces monotonic progress,
// mirroring state.Store's contract.
type fakeStore struct {
	mu        sync.Mutex
	confirmed map[string]uint64
	flushes   int
	// failConfirmWith, when non-nil, is returned from every Confirm.
	failConfirmWith error
}

func newFakeStore() *fakeStore {
	return &fakeStore{confirmed: make(map[string]uint64)}
}

func (f *fakeStore) LastConfirmed(queryKey string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.confirmed[queryKey]
}

func (f *fakeStore) Confirm(queryKey string, block, rangeStart, rangeEnd uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failConfirmWith != nil {
		return f.failConfirmWith
	}

	if current, ok := f.confirmed[queryKey]; ok && block < current {
		return fmt.Errorf("%w: stored=%d attempted=%d", state.ErrProgressRollback, current, block)
	}

	f.confirmed[queryKey] = block
	return nil
}

func (f *fakeStore) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.flushes++
	return nil
}

func makeEvent(block uint64, logIndex uint) types.CallResult {
	return types.CallResult{
		QueryName:   "q",
		Type:        types.Event,
		BlockNumber: block,
		TxIndex:     uint(block),
		LogIndex:    logIndex,
	}
}

func events(blocks ...uint64) map[uint64][]types.CallResult {
	m := make(map[uint64][]types.CallResult)
	for i, b := range blocks {
		m[b] = append(m[b], makeEvent(b, uint(i)))
	}

	return m
}

// --- Tests -----------------------------------------------------------------

func TestRunWritesEveryBlockAndConfirmsRange(t *testing.T) {
	store := newFakeStore()
	collector := &mockCollector{eventsByBlock: events(1, 3, 7)}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	err := r.Run(context.Background(), "key", "q", 1, 10, 3)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Windows of 3 blocks over [1,10]: [1,3] [4,6] [7,9] [10,10]
	wantCalls := []collectorCall{{1, 3}, {4, 6}, {7, 9}, {10, 10}}
	if got := collector.windowCalls(); fmt.Sprint(got) != fmt.Sprint(wantCalls) {
		t.Fatalf("window calls = %v, want %v", got, wantCalls)
	}

	// All three events written, in block order.
	if got := writer.blocks(); fmt.Sprint(got) != "[1 3 7]" {
		t.Fatalf("written blocks = %v, want [1 3 7]", got)
	}

	// Empty windows still advance progress to the end of the range.
	if got := store.LastConfirmed("key"); got != 10 {
		t.Fatalf("confirmed = %d, want 10", got)
	}

	if store.flushes == 0 {
		t.Fatal("progress should have been flushed at least once")
	}
}

func TestRunWritesAllEventsOfABlockBeforeConfirming(t *testing.T) {
	store := newFakeStore()
	collector := &mockCollector{
		eventsByBlock: map[uint64][]types.CallResult{
			5: {makeEvent(5, 0), makeEvent(5, 1), makeEvent(5, 2)},
		},
	}
	writer := &mockWriter{}

	var confirmedAtWrite []uint64
	writer.onWrite = func(_ types.CallResult) {
		// While a block is still being written, it must not be confirmed yet.
		confirmedAtWrite = append(confirmedAtWrite, store.LastConfirmed("key"))
	}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 5, 5, 10); err != nil {
		t.Fatalf("Run: %v", err)
	}

	for _, confirmed := range confirmedAtWrite {
		if confirmed >= 5 {
			t.Fatalf("block 5 was confirmed before all its events were written (confirmed=%d)", confirmed)
		}
	}

	if writer.count() != 3 {
		t.Fatalf("expected 3 writes, got %d", writer.count())
	}

	if got := store.LastConfirmed("key"); got != 5 {
		t.Fatalf("confirmed = %d, want 5", got)
	}
}

func TestResumeSkipsConfirmedBlocks(t *testing.T) {
	store := newFakeStore()
	store.confirmed["key"] = 3 // blocks 1..3 already done in a previous run

	collector := &mockCollector{eventsByBlock: events(1, 3, 7)}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Collection must start at block 4, never re-requesting [1,3].
	for _, call := range collector.windowCalls() {
		if call.from < 4 {
			t.Fatalf("collected already-confirmed window starting at %d", call.from)
		}
	}

	// Only the block-7 event is written; blocks 1 and 3 are not duplicated.
	if got := writer.blocks(); fmt.Sprint(got) != "[7]" {
		t.Fatalf("written blocks = %v, want [7]", got)
	}

	if got := store.LastConfirmed("key"); got != 10 {
		t.Fatalf("confirmed = %d, want 10", got)
	}
}

func TestWriteFailureLeavesBlockUnconfirmed(t *testing.T) {
	store := newFakeStore()
	collector := &mockCollector{eventsByBlock: events(1, 3, 7)}
	writer := &mockWriter{failAtBlock: 7, failErr: errors.New("disk full")}

	r := NewHistoricalRunner(collector, writer, store)
	err := r.Run(context.Background(), "key", "q", 1, 10, 3)
	if err == nil {
		t.Fatal("expected Run to fail when an output write fails")
	}

	// Progress stops at the block before the failed one.
	if got := store.LastConfirmed("key"); got != 6 {
		t.Fatalf("confirmed = %d, want 6 (failed block 7 must not be confirmed)", got)
	}

	// Re-run with a healthy writer: resumes exactly at block 7, no duplicates
	// for the already confirmed blocks.
	healthyWriter := &mockWriter{}
	healthyCollector := &mockCollector{eventsByBlock: events(1, 3, 7)}

	r2 := NewHistoricalRunner(healthyCollector, healthyWriter, store)
	if err := r2.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("resume Run: %v", err)
	}

	if got := healthyWriter.blocks(); fmt.Sprint(got) != "[7]" {
		t.Fatalf("after resume written blocks = %v, want [7]", got)
	}

	for _, call := range healthyCollector.windowCalls() {
		if call.from < 7 {
			t.Fatalf("resume re-collected confirmed window starting at %d", call.from)
		}
	}

	if got := store.LastConfirmed("key"); got != 10 {
		t.Fatalf("confirmed after resume = %d, want 10", got)
	}
}

func TestCollectorFailureLeavesWindowUnconfirmed(t *testing.T) {
	store := newFakeStore()
	boom := errors.New("rpc timeout")
	collector := &mockCollector{
		eventsByBlock: events(1, 3, 7),
		failWindow:    map[uint64]error{4: boom},
	}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 1, 10, 3); err == nil {
		t.Fatal("expected collector failure to surface as a run error")
	}

	// Window [1,3] completed; window [4,6] failed and must not be confirmed.
	if got := store.LastConfirmed("key"); got != 3 {
		t.Fatalf("confirmed = %d, want 3", got)
	}

	// Resume with a working collector and a fresh writer, starting at the
	// failed window.
	goodCollector := &mockCollector{eventsByBlock: events(1, 3, 7)}
	resumeWriter := &mockWriter{}
	r2 := NewHistoricalRunner(goodCollector, resumeWriter, store)
	if err := r2.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("resume Run: %v", err)
	}

	if got := store.LastConfirmed("key"); got != 10 {
		t.Fatalf("confirmed after resume = %d, want 10", got)
	}

	// Only block 7 is written on resume; blocks 1 and 3 are not duplicated.
	if got := resumeWriter.blocks(); fmt.Sprint(got) != "[7]" {
		t.Fatalf("written blocks on resume = %v, want [7]", got)
	}
}

func TestEmptyWindowAdvancesProgress(t *testing.T) {
	store := newFakeStore()
	collector := &mockCollector{eventsByBlock: map[uint64][]types.CallResult{}}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 100, 110, 5); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if writer.count() != 0 {
		t.Fatalf("no writes expected for an empty range, got %d", writer.count())
	}

	if got := store.LastConfirmed("key"); got != 110 {
		t.Fatalf("empty range should confirm through end block, got %d", got)
	}
}

func TestInterruptStopsAtWindowBoundary(t *testing.T) {
	store := newFakeStore()
	collector := &mockCollector{eventsByBlock: events(1, 3, 5)}
	writer := &mockWriter{}

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel while the first window ([1,3]) is being written. The in-flight
	// window must still finish; the next window ([4,6]) must not start.
	writer.onWrite = func(result types.CallResult) {
		if result.BlockNumber == 3 {
			cancel()
		}
	}

	r := NewHistoricalRunner(collector, writer, store)
	err := r.Run(ctx, "key", "q", 1, 10, 3)
	if err != nil {
		t.Fatalf("interruption should be a graceful stop, got error: %v", err)
	}

	// The whole in-flight window finished and was durably confirmed.
	if got := store.LastConfirmed("key"); got != 3 {
		t.Fatalf("confirmed after interrupt = %d, want 3", got)
	}

	// The collector never entered the window after the interrupt.
	for _, call := range collector.windowCalls() {
		if call.from > 3 {
			t.Fatalf("no window past the interrupt boundary should be collected, got %v", call)
		}
	}

	if store.flushes == 0 {
		t.Fatal("confirmed progress must be flushed on interrupt")
	}

	// A subsequent run with a fresh context picks up where it stopped.
	r2 := NewHistoricalRunner(
		&mockCollector{eventsByBlock: events(1, 3, 5)},
		&mockWriter{},
		store,
	)
	if err := r2.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("resume after interrupt: %v", err)
	}

	if got := store.LastConfirmed("key"); got != 10 {
		t.Fatalf("confirmed after resume = %d, want 10", got)
	}
}

func TestInterruptDuringCollectionIsGraceful(t *testing.T) {
	store := newFakeStore()
	entered := make(chan struct{}, 1)
	collector := &mockCollector{blockUntilCancel: entered}
	writer := &mockWriter{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() {
		r := NewHistoricalRunner(collector, writer, store)
		done <- r.Run(ctx, "key", "q", 1, 10, 3)
	}()

	<-entered
	cancel()

	if err := <-done; err != nil {
		t.Fatalf("interruption during collection should be graceful, got: %v", err)
	}
}

func TestInFlightWriteCompletesBeforeStop(t *testing.T) {
	store := newFakeStore()
	// Two events in block 5 inside one window.
	collector := &mockCollector{
		eventsByBlock: map[uint64][]types.CallResult{
			5: {makeEvent(5, 0), makeEvent(5, 1)},
		},
	}
	writer := &mockWriter{}
	ctx, cancel := context.WithCancel(context.Background())

	// Cancel while the first event of the block is being written: the second
	// event must still be written and the block confirmed.
	writer.onWrite = func(result types.CallResult) {
		if result.LogIndex == 0 {
			cancel()
		}
	}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(ctx, "key", "q", 5, 5, 10); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if writer.count() != 2 {
		t.Fatalf("both in-flight events must be written, got %d", writer.count())
	}

	if got := store.LastConfirmed("key"); got != 5 {
		t.Fatalf("block with in-flight writes must be confirmed, got %d", got)
	}
}

func TestRecollectedBlockProducesIdenticalOutput(t *testing.T) {
	// The collector contract guarantees deterministic order, so both runs get
	// the same input sequence for the recollected block.
	eventsByBlock := map[uint64][]types.CallResult{
		5: {makeEvent(5, 0), makeEvent(5, 1), makeEvent(5, 2)},
	}

	// Reference: a fully successful run, capturing what a first-time success
	// would write.
	refStore := newFakeStore()
	refWriter := &mockWriter{}
	refRunner := NewHistoricalRunner(&mockCollector{eventsByBlock: eventsByBlock}, refWriter, refStore)
	if err := refRunner.Run(context.Background(), "key", "q", 5, 5, 10); err != nil {
		t.Fatalf("reference run: %v", err)
	}

	// Failing run: the first event write fails, so nothing lands and block 5
	// stays unconfirmed.
	store := newFakeStore()
	failWriter := &mockWriter{failAtBlock: 5, failErr: errors.New("transient")}
	failRunner := NewHistoricalRunner(&mockCollector{eventsByBlock: eventsByBlock}, failWriter, store)
	if err := failRunner.Run(context.Background(), "key", "q", 5, 5, 10); err == nil {
		t.Fatal("expected failing run to return an error")
	}

	if failWriter.count() != 0 {
		t.Fatalf("failed writes must not be recorded, got %d", failWriter.count())
	}

	if got := store.LastConfirmed("key"); got != 0 {
		t.Fatalf("failed block must be unconfirmed, got %d", got)
	}

	// Resume: recollect the same block and verify byte-for-byte event order
	// matches the successful reference.
	resumeWriter := &mockWriter{}
	resumeRunner := NewHistoricalRunner(&mockCollector{eventsByBlock: eventsByBlock}, resumeWriter, store)
	if err := resumeRunner.Run(context.Background(), "key", "q", 5, 5, 10); err != nil {
		t.Fatalf("resume run: %v", err)
	}

	if resumeWriter.count() != refWriter.count() {
		t.Fatalf("recollected event count = %d, want %d", resumeWriter.count(), refWriter.count())
	}

	for i := range refWriter.written {
		if resumeWriter.written[i].LogIndex != refWriter.written[i].LogIndex {
			t.Fatalf("recollected order mismatch at %d: got logIndex %d, want %d",
				i, resumeWriter.written[i].LogIndex, refWriter.written[i].LogIndex)
		}
	}
}

func TestIndependentQueriesDoNotInterfere(t *testing.T) {
	store := newFakeStore()

	// Query A fails at block 7, query B sails through.
	collectorA := &mockCollector{eventsByBlock: events(1, 7)}
	writerA := &mockWriter{failAtBlock: 7, failErr: errors.New("boom")}

	collectorB := &mockCollector{eventsByBlock: events(2)}
	writerB := &mockWriter{}

	var wg sync.WaitGroup
	wg.Add(2)

	var errA error
	go func() {
		defer wg.Done()
		errA = NewHistoricalRunner(collectorA, writerA, store).Run(context.Background(), "keyA", "a", 1, 10, 3)
	}()

	go func() {
		defer wg.Done()
		_ = NewHistoricalRunner(collectorB, writerB, store).Run(context.Background(), "keyB", "b", 1, 10, 3)
	}()

	wg.Wait()

	if errA == nil {
		t.Fatal("query A should have failed")
	}

	if got := store.LastConfirmed("keyA"); got != 6 {
		t.Fatalf("query A confirmed = %d, want 6", got)
	}

	if got := store.LastConfirmed("keyB"); got != 10 {
		t.Fatalf("query B confirmed = %d, want 10 (must be unaffected by A's failure)", got)
	}
}

func TestProgressRollbackErrorPropagates(t *testing.T) {
	store := newFakeStore()
	store.failConfirmWith = state.ErrProgressRollback
	collector := &mockCollector{eventsByBlock: events(1)}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	err := r.Run(context.Background(), "key", "q", 1, 5, 2)
	if !errors.Is(err, state.ErrProgressRollback) {
		t.Fatalf("expected ErrProgressRollback, got %v", err)
	}
}

func TestInvalidArguments(t *testing.T) {
	r := NewHistoricalRunner(&mockCollector{}, &mockWriter{}, newFakeStore())

	if err := r.Run(context.Background(), "k", "q", 10, 5, 2); err == nil {
		t.Fatal("end < start should be rejected")
	}

	if err := r.Run(context.Background(), "k", "q", 1, 5, 0); err == nil {
		t.Fatal("zero window size should be rejected")
	}
}

func TestFullyConfirmedRangeIsSkipped(t *testing.T) {
	store := newFakeStore()
	store.confirmed["key"] = 10
	collector := &mockCollector{eventsByBlock: events(1, 3, 7)}
	writer := &mockWriter{}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(collector.windowCalls()) != 0 {
		t.Fatalf("no collection expected for fully confirmed range, got %v", collector.windowCalls())
	}

	if writer.count() != 0 {
		t.Fatalf("no writes expected for fully confirmed range, got %d", writer.count())
	}
}

func TestRunWithRealStoreSurvivesReopen(t *testing.T) {
	dir := t.TempDir()

	store, err := state.OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	collector := &mockCollector{eventsByBlock: events(2, 8)}
	writer := &mockWriter{failAtBlock: 8, failErr: errors.New("output down")}

	r := NewHistoricalRunner(collector, writer, store)
	if err := r.Run(context.Background(), "key", "q", 1, 10, 3); err == nil {
		t.Fatal("expected first run to fail at block 8")
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen the store like a brand new process.
	reopened, err := state.OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	if got := reopened.LastConfirmed("key"); got != 6 {
		t.Fatalf("persisted confirmed block = %d, want 6", got)
	}

	writer2 := &mockWriter{}
	collector2 := &mockCollector{eventsByBlock: events(2, 8)}
	r2 := NewHistoricalRunner(collector2, writer2, reopened)
	if err := r2.Run(context.Background(), "key", "q", 1, 10, 3); err != nil {
		t.Fatalf("resume run: %v", err)
	}

	if got := reopened.LastConfirmed("key"); got != 10 {
		t.Fatalf("final confirmed block = %d, want 10", got)
	}

	// Only the block-8 event is written after resume; block 2 is not duplicated.
	if got := writer2.blocks(); fmt.Sprint(got) != "[8]" {
		t.Fatalf("post-reopen writes = %v, want [8]", got)
	}
}
