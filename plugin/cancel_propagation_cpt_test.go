package plugin

// End-to-end coverage for caller-disconnect cancellation in the Execute chain.
//
// Every test drives the real [Plugin.execute] handler (directly with a
// cancellable [row_stream.Sender], through the in-process LocalPluginStream, or
// over a real bufconn gRPC connection) against a fixture table whose list and
// optional row hydrate cooperate with their context. The acceptance properties
// are observed through behaviour:
//
//   - after cancellation no further row is delivered to the caller;
//   - the blocked fetch/hydrate goroutines and rate-limiter slots are released;
//   - a shared cache scan keeps serving the uncancelled subscriber with every row;
//   - when the last subscriber leaves the shared scan is torn down and a later
//     identical call starts a fresh scan instead of reusing stale state;
//   - call ids are released on every exit path and stay usable by later calls,
//     and concurrent calls that reuse an id stay independent.

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/turbot/steampipe-plugin-sdk/v6/anywhere"
	"github.com/turbot/steampipe-plugin-sdk/v6/error_helpers"
	sdkgrpc "github.com/turbot/steampipe-plugin-sdk/v6/grpc"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	pluginshared "github.com/turbot/steampipe-plugin-sdk/v6/grpc/shared"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
	"github.com/turbot/steampipe-plugin-sdk/v6/rate_limiter"
	"github.com/turbot/steampipe-plugin-sdk/v6/row_stream"
	grpclib "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const (
	cptConn  = "cpt-conn"
	cptTable = "cpt_widget"
	// cptWait is the generous deadline for an asynchronous outcome. The suite is
	// also run under -race on Windows, where scheduling is slow.
	cptWait = 30 * time.Second
)

// cptWidget is the item the fixture list returns; the "id" column reads ID.
type cptWidget struct {
	ID string
}

// cptFixture is the behaviour of the fixture table's list and slot hydrate.
type cptFixture struct {
	mu       sync.Mutex
	ids      []string
	blockAt  atomic.Int32 // block the list after emitting this many rows (1-based); 0 = never
	rowDelay time.Duration

	inFlight  atomic.Int64 // list hydrate currently running
	listCalls atomic.Int64 // number of list hydrate invocations (proves fresh scans)

	// concurrency-limited value hydrate used by the token-release test
	slotBlock    atomic.Bool
	slotInFlight atomic.Int64
	slotStarted  chan struct{}
}

func (f *cptFixture) setIDs(ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = append([]string(nil), ids...)
}

func (f *cptFixture) snapshotIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ids...)
}

// cptListFunc is the table's ListConfig.Hydrate closure. It emits the configured
// rows through QueryData and blocks after blockAt rows until its context is
// cancelled, modelling a slow upstream pull that must respond to cancellation.
func cptListFunc(f *cptFixture) HydrateFunc {
	return func(ctx context.Context, d *QueryData, _ *HydrateData) (any, error) {
		f.listCalls.Add(1)
		f.inFlight.Add(1)
		defer f.inFlight.Add(-1)

		ids := f.snapshotIDs()
		blockAt := int(f.blockAt.Load())
		for i, id := range ids {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			d.StreamListItem(ctx, cptWidget{ID: id})
			if blockAt > 0 && i+1 == blockAt {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if f.rowDelay > 0 {
				select {
				case <-time.After(f.rowDelay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
		return nil, nil
	}
}

// cptSlotHydrate is a row hydrate gated by a MaxConcurrency:1 limiter. When
// slotBlock is set it holds the slot until cancelled, letting a test prove the
// concurrency token is released after a cancelled query.
func (f *cptFixture) cptSlotHydrate(ctx context.Context, _ *QueryData, h *HydrateData) (any, error) {
	f.slotInFlight.Add(1)
	defer f.slotInFlight.Add(-1)
	select {
	case f.slotStarted <- struct{}{}:
	default:
	}
	if f.slotBlock.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.Item.(cptWidget).ID, nil
}

// cptSender is a row_stream.Sender with a context the test can cancel and an exact
// record of every row it was asked to send. cancelAt makes the sender cancel its
// own context after recording that many rows, which deterministically models the
// caller stopping after a limited number of rows.
type cptSender struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	rows        []*proto.ExecuteResponse
	afterCancel atomic.Int64
	cancelAt    int
	cancelOnce  sync.Once
}

var _ row_stream.Sender = (*cptSender)(nil)

func newCPTSender() *cptSender {
	ctx, cancel := context.WithCancel(context.Background())
	return &cptSender{ctx: ctx, cancel: cancel}
}

func (s *cptSender) Context() context.Context { return s.ctx }

func (s *cptSender) Cancel() { s.cancel() }

func (s *cptSender) Send(r *proto.ExecuteResponse) error {
	if r != nil && r.Row != nil {
		s.mu.Lock()
		s.rows = append(s.rows, r)
		n := len(s.rows)
		s.mu.Unlock()
		if s.ctx.Err() != nil {
			s.afterCancel.Add(1)
		}
		if s.cancelAt > 0 && n == s.cancelAt {
			s.cancelOnce.Do(s.cancel)
		}
	}
	return s.ctx.Err()
}

func (s *cptSender) rowCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

func (s *cptSender) rowIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.rows))
	for _, r := range s.rows {
		ids = append(ids, r.Row.Columns["id"].GetStringValue())
	}
	return ids
}

func (s *cptSender) valueIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.rows))
	for _, r := range s.rows {
		ids = append(ids, r.Row.Columns["value"].GetStringValue())
	}
	return ids
}

func cptIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = cptID(prefix, i)
	}
	return ids
}

func cptID(prefix string, i int) string {
	return prefix + "-" + itoaCPT(i)
}

// itoaCPT avoids pulling strconv into the small helper surface.
func itoaCPT(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}

func cptWaitUntil(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(cptWait)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", cptWait, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func cptWaitDone(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(cptWait):
		t.Fatalf("%s did not return within %s", what, cptWait)
		return nil
	}
}

func cptAssertOrderedIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d rows %v, want %d rows %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d = %q, want %q (full got: %v)", i, got[i], want[i], got)
		}
	}
}

func cptAssertIDSet(t *testing.T, got []string, want ...string) {
	t.Helper()
	counts := map[string]int{}
	for _, id := range got {
		counts[id]++
	}
	for _, id := range want {
		if counts[id] != 1 {
			t.Fatalf("row %q count = %d in %v, want exactly 1", id, counts[id], got)
		}
		delete(counts, id)
	}
	for id, n := range counts {
		t.Fatalf("unexpected row %q (%d times) in %v", id, n, got)
	}
}

// cptAssertSubset asserts every got id is one of want and no id repeats.
// Used for a cancelled call that may deliver a prefix of an unordered result.
func cptAssertSubset(t *testing.T, got []string, want ...string) {
	t.Helper()
	allowed := map[string]struct{}{}
	for _, id := range want {
		allowed[id] = struct{}{}
	}
	seen := map[string]int{}
	for _, id := range got {
		if _, ok := allowed[id]; !ok {
			t.Fatalf("row %q is not part of the expected result %v (got %v)", id, want, got)
		}
		seen[id]++
		if seen[id] > 1 {
			t.Fatalf("row %q delivered %d times in %v", id, seen[id], got)
		}
	}
}

// cptWaitCallIDsFree polls until all ids are removed from the call-id lookup.
// The in-process stream path runs p.execute in a separate goroutine, so release
// is observed asynchronously after the caller's Recv unblocks on cancellation.
func cptWaitCallIDsFree(t *testing.T, p *Plugin, ids ...string) {
	t.Helper()
	cptWaitUntil(t, "call ids %v to be released", func() bool {
		p.callIdLookupMut.RLock()
		defer p.callIdLookupMut.RUnlock()
		for _, id := range ids {
			if _, ok := p.callIdLookup[id]; ok {
				return false
			}
		}
		return true
	})
}

func cptRequest(callID string, columns []string, cacheEnabled bool, ttl int64) *proto.ExecuteRequest {
	return &proto.ExecuteRequest{
		Table:                 cptTable,
		CallId:                callID,
		Connection:            cptConn,
		QueryContext:          proto.NewQueryContext(columns, nil, -1, nil),
		CacheEnabled:          cacheEnabled, //nolint:staticcheck // deprecated field mirrored for pre-v16 compatibility
		ExecuteConnectionData: map[string]*proto.ExecuteConnectionData{cptConn: {CacheEnabled: cacheEnabled, CacheTtl: ttl}},
	}
}

// cptNewPlugin builds and initialises a plugin with the fixture table and one
// connection (which creates the query cache). When withSlotLimiter is set the
// table also exposes the concurrency-limited "value" hydrate.
func cptNewPlugin(t *testing.T, f *cptFixture, withSlotLimiter bool) *Plugin {
	t.Helper()
	columns := []*Column{{Name: "id", Type: proto.ColumnType_STRING, Transform: transform.FromField("ID")}}
	table := &Table{
		Name:    cptTable,
		Columns: columns,
		List:    &ListConfig{Hydrate: cptListFunc(f)},
	}
	var limiters []*rate_limiter.Definition
	if withSlotLimiter {
		f.slotStarted = make(chan struct{}, 1)
		table.Columns = append(table.Columns, &Column{
			Name:      "value",
			Type:      proto.ColumnType_STRING,
			Hydrate:   f.cptSlotHydrate,
			Transform: transform.FromValue(),
		})
		table.HydrateConfig = []HydrateConfig{{
			Func: f.cptSlotHydrate,
			Tags: map[string]string{"service": "cpt"},
		}}
		limiters = []*rate_limiter.Definition{{
			Name:           "cpt_slot_limiter",
			MaxConcurrency: 1,
			Scope:          []string{"connection"},
			Where:          "service = 'cpt'",
		}}
	}

	p := &Plugin{
		Name:         "cpt-cancel-fixture",
		Logger:       hclog.NewNullLogger(),
		TableMap:     map[string]*Table{cptTable: table},
		RateLimiters: limiters,
	}
	p.initialise(p.Logger)

	configs := []*proto.ConnectionConfig{{
		Connection:      cptConn,
		Plugin:          p.Name,
		PluginShortName: "cpt",
		PluginInstance:  p.Name,
	}}
	failed, err := p.setAllConnectionConfigs(configs, 64)
	if err != nil || len(failed) != 0 {
		t.Fatalf("setAllConnectionConfigs failed: err=%v failed=%v", err, failed)
	}
	return p
}

func cptRunExecute(p *Plugin, req *proto.ExecuteRequest, s row_stream.Sender) <-chan error {
	done := make(chan error, 1)
	go func() { done <- p.execute(req, s) }()
	return done
}

// cptSubscriberCount reports the number of readers currently attached to the
// cache set request keyed by connectionCallID, or -1 when no scan is registered.
func cptSubscriberCount(p *Plugin, connectionCallID string) int {
	return p.queryCache.SubscriberCount(connectionCallID)
}

func cptWaitSubscribers(t *testing.T, p *Plugin, connectionCallID string, want int) {
	t.Helper()
	cptWaitUntil(t, "the scan to have %d subscribers (%s)", func() bool {
		return cptSubscriberCount(p, connectionCallID) == want
	})
}

func cptAssertCallIDsFree(t *testing.T, p *Plugin, ids ...string) {
	t.Helper()
	p.callIdLookupMut.RLock()
	defer p.callIdLookupMut.RUnlock()
	for _, id := range ids {
		if _, ok := p.callIdLookup[id]; ok {
			t.Errorf("call id %q is still registered after Execute returned", id)
		}
	}
}

func cptPluginServer(p *Plugin) *sdkgrpc.PluginServer {
	return sdkgrpc.NewPluginServer(
		p.Name,
		p.setConnectionConfig,
		p.setAllConnectionConfigs,
		p.updateConnectionConfigs,
		p.getSchema,
		p.execute,
		p.establishMessageStream,
		p.setCacheOptions,
		p.setRateLimiters,
		p.getRateLimiters,
		p.setConnectionCacheOptions,
		p.getSchemaMode,
	)
}

// Cache disabled: cancelling while the fetch is blocked stops the whole chain,
// no further row is delivered, the fetch goroutine exits and the call id is
// released and reusable by a later completing call.
func TestCPT_CacheDisabledCancelStopsChainAndReusesCallID(t *testing.T) {
	f := &cptFixture{ids: []string{"cpt-disc-only"}}
	f.blockAt.Store(1)
	p := cptNewPlugin(t, f, false)

	s := newCPTSender()
	req := cptRequest("cpt-disc", []string{"id"}, false, 0)
	done := cptRunExecute(p, req, s)

	cptWaitUntil(t, "the first row to be sent", func() bool { return s.rowCount() == 1 })
	cptAssertOrderedIDs(t, s.rowIDs(), "cpt-disc-only")

	s.Cancel()
	err := cptWaitDone(t, "cancelled cache-disabled Execute", done)
	if !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("cancelled Execute returned %v, want a context cancellation error", err)
	}
	cptWaitUntil(t, "the blocked list goroutine to exit", func() bool { return f.inFlight.Load() == 0 })
	if n := s.afterCancel.Load(); n != 0 {
		t.Errorf("%d Send calls happened after the sender context was cancelled", n)
	}
	cptAssertCallIDsFree(t, p, "cpt-disc")

	// The same call identifier must be usable by a later, completing call.
	f.setIDs([]string{"cpt-disc-next-0", "cpt-disc-next-1"})
	f.blockAt.Store(0)
	s2 := newCPTSender()
	req2 := cptRequest("cpt-disc", []string{"id"}, false, 0)
	done2 := cptRunExecute(p, req2, s2)
	cptWaitUntil(t, "the reuse call to stream both rows", func() bool { return s2.rowCount() == 2 })
	if err := cptWaitDone(t, "reuse Execute", done2); err != nil {
		t.Fatalf("reuse call with the cancelled call id failed: %v", err)
	}
	// Unsorted rows are built concurrently and may arrive in any order.
	cptAssertIDSet(t, s2.rowIDs(), "cpt-disc-next-0", "cpt-disc-next-1")
	cptAssertCallIDsFree(t, p, "cpt-disc")
}

// Cache enabled with two concurrent identical calls sharing one scan: cancelling
// the call that started the scan must not corrupt or hang the other call, which
// receives every row exactly once. The cancelled owner ends and its id is
// released; the completed shared result is then readable under the owner's id.
func TestCPT_CacheEnabledSharedScanCancelledOwnerKeepsOtherComplete(t *testing.T) {
	const n = 40
	want := cptIDs("cpt-share", n)
	f := &cptFixture{ids: want, rowDelay: 2 * time.Millisecond}
	p := cptNewPlugin(t, f, false)

	const callA = "cpt-share-a"
	const callB = "cpt-share-b"
	connCallA := sdkgrpc.BuildConnectionCallId(callA, cptConn)

	sA, sB := newCPTSender(), newCPTSender()
	reqA := cptRequest(callA, []string{"id"}, true, 0)
	reqB := cptRequest(callB, []string{"id"}, true, 0)
	doneA := cptRunExecute(p, reqA, sA)

	// Wait until A's scan exists and A's own subscriber is attached, then start B
	// and wait until B has joined the SAME scan (two subscribers).
	cptWaitSubscribers(t, p, connCallA, 1)
	doneB := cptRunExecute(p, reqB, sB)
	cptWaitSubscribers(t, p, connCallA, 2)

	// The scan-owning call disconnects; B is still subscribed and keeps the scan alive.
	sA.Cancel()

	if err := cptWaitDone(t, "uncancelled shared call B", doneB); err != nil {
		t.Fatalf("the uncancelled shared call failed: %v", err)
	}
	// The scan stores rows in row-build completion order; an unsorted query
	// makes no ordering promise, so B must receive every id exactly once.
	cptAssertIDSet(t, sB.rowIDs(), want...)

	// A drives the shared scan to its end (EndSet waits for B); it must not hang
	// after its caller disconnected.
	_ = cptWaitDone(t, "cancelled owner call A", doneA)
	cptWaitUntil(t, "the shared list goroutine to exit", func() bool { return f.inFlight.Load() == 0 })

	if got := sA.rowCount(); got >= n {
		t.Errorf("cancelled owner A received %d rows, want a partial result (< %d)", got, n)
	}
	if n := sA.afterCancel.Load(); n != 0 {
		t.Errorf("%d rows were sent to A after its context was cancelled", n)
	}
	cptAssertCallIDsFree(t, p, callA, callB)

	// The cancelled owner's identifier is reusable: a later identical call with
	// the same id reads the completed cached result (ttl 3600) without a new scan.
	sC := newCPTSender()
	reqC := cptRequest(callA, []string{"id"}, true, 3600)
	doneC := cptRunExecute(p, reqC, sC)
	cptWaitUntil(t, "reuse call C to receive all rows", func() bool { return sC.rowCount() == n })
	if err := cptWaitDone(t, "reuse-after-shared-cancel call C", doneC); err != nil {
		t.Fatalf("call reusing the cancelled owner id failed: %v", err)
	}
	cptAssertIDSet(t, sC.rowIDs(), want...)
	if calls := f.listCalls.Load(); calls != 1 {
		t.Errorf("the cache-hit reuse triggered %d list calls, want exactly the original 1 scan", calls)
	}
	cptAssertCallIDsFree(t, p, callA)
}

// Cache enabled, single subscriber: cancelling the only reader tears the shared
// pull down promptly (the blocked fetch goroutine exits). A later identical call
// reusing the same id starts a fresh scan with fresh rows rather than joining
// the abandoned intermediate state.
func TestCPT_CacheEnabledLastSubscriberTearDownAndRestart(t *testing.T) {
	f := &cptFixture{ids: []string{"cpt-last-0"}}
	f.blockAt.Store(1)
	p := cptNewPlugin(t, f, false)

	const callID = "cpt-last"
	s := newCPTSender()
	req := cptRequest(callID, []string{"id"}, true, 0)
	done := cptRunExecute(p, req, s)

	cptWaitUntil(t, "the scan's first row", func() bool { return s.rowCount() == 1 })
	cptAssertOrderedIDs(t, s.rowIDs(), "cpt-last-0")
	s.Cancel()

	err := cptWaitDone(t, "last-subscriber cancelled Execute", done)
	if !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("cancelled Execute returned %v, want a context cancellation error", err)
	}
	cptWaitUntil(t, "the torn-down scan's list goroutine to exit", func() bool { return f.inFlight.Load() == 0 })
	if n := s.afterCancel.Load(); n != 0 {
		t.Errorf("%d rows sent after the last subscriber cancelled", n)
	}
	cptAssertCallIDsFree(t, p, callID)

	// A new identical query reusing the cancelled id must start a new scan and complete.
	f.setIDs([]string{"cpt-restart-0", "cpt-restart-1", "cpt-restart-2"})
	f.blockAt.Store(0)
	beforeCalls := f.listCalls.Load()
	s2 := newCPTSender()
	req2 := cptRequest(callID, []string{"id"}, true, 0)
	done2 := cptRunExecute(p, req2, s2)
	cptWaitUntil(t, "restarted scan to stream all rows", func() bool { return s2.rowCount() == 3 })
	if err := cptWaitDone(t, "restarted scan Execute", done2); err != nil {
		t.Fatalf("restarted scan with reused id failed: %v", err)
	}
	cptAssertIDSet(t, s2.rowIDs(), "cpt-restart-0", "cpt-restart-1", "cpt-restart-2")
	if calls := f.listCalls.Load(); calls <= beforeCalls {
		t.Errorf("restart did not start a new pull: list calls before=%d after=%d", beforeCalls, calls)
	}
	cptAssertCallIDsFree(t, p, callID)
}

// Two concurrent calls on the same connection that reuse the exact same CallId:
// the dedupe logic suffixes the second id so the calls are independent; both get
// every row; the identifier map is empty afterwards and the bare id is reusable.
func TestCPT_ConcurrentSameCallIDsAreIndependentAndReusable(t *testing.T) {
	const n = 8
	want := cptIDs("cpt-dup", n)
	f := &cptFixture{ids: want}
	p := cptNewPlugin(t, f, false)

	s1, s2 := newCPTSender(), newCPTSender()
	req1 := cptRequest("cpt-dup", []string{"id"}, true, 0)
	req2 := cptRequest("cpt-dup", []string{"id"}, true, 0)

	start := make(chan struct{})
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	for _, sc := range []struct {
		req *proto.ExecuteRequest
		s   *cptSender
	}{{req1, s1}, {req2, s2}} {
		wg.Add(1)
		go func(req *proto.ExecuteRequest, s *cptSender) {
			defer wg.Done()
			<-start
			errCh <- p.execute(req, s)
		}(sc.req, sc.s)
	}
	close(start)

	cptWaitUntil(t, "sender 1 all rows", func() bool { return s1.rowCount() == n })
	cptWaitUntil(t, "sender 2 all rows", func() bool { return s2.rowCount() == n })
	for i := 0; i < 2; i++ {
		if err := cptWaitDone(t, "concurrent same-id call", errCh); err != nil {
			t.Fatalf("concurrent same-id call %d failed: %v", i, err)
		}
	}
	wg.Wait()
	cptAssertIDSet(t, s1.rowIDs(), want...)
	cptAssertIDSet(t, s2.rowIDs(), want...)

	p.callIdLookupMut.RLock()
	leftover := len(p.callIdLookup)
	p.callIdLookupMut.RUnlock()
	if leftover != 0 {
		t.Errorf("callIdLookup has %d entries after the concurrent calls finished", leftover)
	}

	// The bare identifier is usable again after both calls ended (cache hit).
	s3 := newCPTSender()
	req3 := cptRequest("cpt-dup", []string{"id"}, true, 3600)
	done3 := cptRunExecute(p, req3, s3)
	cptWaitUntil(t, "post-concurrency reuse to receive rows", func() bool { return s3.rowCount() == n })
	if err := cptWaitDone(t, "post-concurrency reuse", done3); err != nil {
		t.Fatalf("reuse of the duplicated call id failed: %v", err)
	}
	cptAssertIDSet(t, s3.rowIDs(), want...)
	cptAssertCallIDsFree(t, p, "cpt-dup")
}

// A concurrency token held by a cancelled row hydrate behind a MaxConcurrency:1
// limiter is released: a later query through the same limiter instance acquires
// the slot and completes promptly.
func TestCPT_RateLimiterSlotReleasedAfterCancel(t *testing.T) {
	f := &cptFixture{ids: []string{"cpt-slot-0", "cpt-slot-1"}}
	f.slotBlock.Store(true)
	p := cptNewPlugin(t, f, true)

	s := newCPTSender()
	req := cptRequest("cpt-slot-cancel", []string{"id", "value"}, false, 0)
	done := cptRunExecute(p, req, s)

	select {
	case <-f.slotStarted:
	case <-time.After(cptWait):
		t.Fatal("the limited slot hydrate never started")
	}

	s.Cancel()
	err := cptWaitDone(t, "cancelled limited Execute", done)
	if !error_helpers.IsContextCancelledError(err) {
		t.Fatalf("cancelled limited Execute returned %v, want cancellation", err)
	}
	cptWaitUntil(t, "the blocked slot hydrate goroutine to exit", func() bool { return f.slotInFlight.Load() == 0 })

	// Release the gate; the same limiter instance (same connection+tags scope)
	// must have its concurrency slot free.
	f.slotBlock.Store(false)
	sp := newCPTSender()
	reqP := cptRequest("cpt-slot-probe", []string{"id", "value"}, false, 0)
	doneP := cptRunExecute(p, reqP, sp)
	cptWaitUntil(t, "probe query to stream both rows", func() bool { return sp.rowCount() == 2 })
	if err := cptWaitDone(t, "probe after cancelled limited query", doneP); err != nil {
		t.Fatalf("probe query could not acquire the released limiter slot: %v", err)
	}
	cptAssertIDSet(t, sp.rowIDs(), "cpt-slot-0", "cpt-slot-1")
	cptAssertIDSet(t, sp.valueIDs(), "cpt-slot-0", "cpt-slot-1")
}

// Cancellation over the real gRPC transport: cancelling the client context
// cancels the server stream context; the blocked fixture fetch stops and its
// goroutine is released; the client Recv ends with Canceled.
func TestCPT_RealGRPCStreamCancellation(t *testing.T) {
	f := &cptFixture{ids: []string{"cptg-0"}}
	f.blockAt.Store(1)
	p := cptNewPlugin(t, f, false)

	listener := bufconn.Listen(1 << 20)
	gs := grpclib.NewServer()
	srv := cptPluginServer(p)
	proto.RegisterWrapperPluginServer(gs, &pluginshared.GRPCServer{Impl: srv})
	go func() { _ = gs.Serve(listener) }()
	t.Cleanup(gs.Stop)

	conn, err := grpclib.NewClient("passthrough:///bufconn",
		grpclib.WithTransportCredentials(insecure.NewCredentials()),
		grpclib.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := proto.NewWrapperPluginClient(conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := client.Execute(ctx, cptRequest("cptg-grpc", []string{"id"}, false, 0))
	if err != nil {
		t.Fatalf("Execute RPC: %v", err)
	}

	var recvRows atomic.Int64
	recvDone := make(chan error, 1)
	go func() {
		for {
			resp, recvErr := stream.Recv()
			if recvErr != nil {
				recvDone <- recvErr
				return
			}
			if resp != nil && resp.Row != nil {
				recvRows.Add(1)
			}
		}
	}()

	cptWaitUntil(t, "the gRPC client to receive the first row", func() bool { return recvRows.Load() == 1 })
	cptWaitUntil(t, "the fixture fetch to be blocked", func() bool { return f.inFlight.Load() == 1 })

	cancel()
	select {
	case recvErr := <-recvDone:
		if !error_helpers.IsContextCancelledError(recvErr) && status.Code(recvErr) != codes.Canceled {
			t.Fatalf("Recv after cancel returned %v (code %s), want cancellation", recvErr, status.Code(recvErr))
		}
	case <-time.After(cptWait):
		t.Fatal("the gRPC stream did not end after the client cancelled")
	}
	cptWaitUntil(t, "the server-side fixture goroutine to exit", func() bool { return f.inFlight.Load() == 0 })
}

// The in-process/local stream path (CallExecuteAsync + anywhere.LocalPluginStream,
// used by in-process plugin connections) must also respond to cancellation.
func TestCPT_LocalPluginStreamCancellation(t *testing.T) {
	f := &cptFixture{ids: []string{"cpt-local-0"}}
	f.blockAt.Store(1)
	p := cptNewPlugin(t, f, false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := anywhere.NewLocalPluginStream(ctx)
	srv := cptPluginServer(p)
	srv.CallExecuteAsync(cptRequest("cpt-local", []string{"id"}, false, 0), stream)

	var recvRows atomic.Int64
	recvErrCh := make(chan error, 1)
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				recvErrCh <- err
				return
			}
			if resp == nil {
				recvErrCh <- nil
				return
			}
			if resp.Row != nil {
				recvRows.Add(1)
			}
		}
	}()

	cptWaitUntil(t, "the local stream to deliver the first row", func() bool { return recvRows.Load() == 1 })
	cptWaitUntil(t, "the fixture fetch to be blocked", func() bool { return f.inFlight.Load() == 1 })

	cancel()
	select {
	case err := <-recvErrCh:
		if err == nil || !error_helpers.IsContextCancelledError(err) {
			t.Fatalf("LocalPluginStream Recv after cancel returned %v, want context cancellation", err)
		}
	case <-time.After(cptWait):
		t.Fatal("the local stream did not end after its context was cancelled")
	}
	cptWaitUntil(t, "the server-side fixture goroutine to exit", func() bool { return f.inFlight.Load() == 0 })
	// CallExecuteAsync runs p.execute in its own goroutine; the call id is released
	// when that handler unwinds, which may be a moment after Recv observed cancel.
	cptWaitCallIDsFree(t, p, "cpt-local")
}

// A cache HIT must stop streaming when the caller cancels: the second call reads
// the result seeded by the first (no new list pull), delivers only the rows sent
// before cancellation, and releases its call id.
func TestCPT_CacheHitStopsWhenCallerCancels(t *testing.T) {
	const n = 6
	want := cptIDs("cpt-hit", n)
	f := &cptFixture{ids: want}
	p := cptNewPlugin(t, f, false)

	s1 := newCPTSender()
	done1 := cptRunExecute(p, cptRequest("cpt-hit-seed", []string{"id"}, true, 3600), s1)
	cptWaitUntil(t, "the seed query to stream all rows", func() bool { return s1.rowCount() == n })
	if err := cptWaitDone(t, "cache seed", done1); err != nil {
		t.Fatalf("cache seed query failed: %v", err)
	}
	if calls := f.listCalls.Load(); calls != 1 {
		t.Fatalf("seed list calls = %d, want 1", calls)
	}
	cptAssertIDSet(t, s1.rowIDs(), want...)

	// The hit query cancels itself after two rows, as a LIMIT/early close would.
	s2 := newCPTSender()
	s2.cancelAt = 2
	done2 := cptRunExecute(p, cptRequest("cpt-hit-cancel", []string{"id"}, true, 3600), s2)
	_ = cptWaitDone(t, "cancelled cache-hit Execute", done2)

	if got := s2.rowCount(); got != 2 {
		t.Errorf("the cancelled cache-hit call delivered %d rows, want exactly the 2 rows before cancel", got)
	}
	// The stored result is in row-build order, so the two pre-cancel rows are an
	// arbitrary pair of the seeded ids.
	cptAssertSubset(t, s2.rowIDs(), want...)
	if calls := f.listCalls.Load(); calls != 1 {
		t.Errorf("the cancelled cache-hit call triggered a new scan (list calls=%d), want a pure cache hit", calls)
	}
	cptAssertCallIDsFree(t, p, "cpt-hit-seed", "cpt-hit-cancel")
}
