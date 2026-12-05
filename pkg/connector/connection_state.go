package connector

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
)

// connectionGeneration identifies one connection attempt. Every reconnect bumps the
// generation, which makes callbacks, event handlers and timers created by older
// attempts stale. A stale generation must never be allowed to mutate the state of
// the connection that replaced it.
type connectionGeneration struct {
	current atomic.Uint64
}

func (g *connectionGeneration) Next() uint64 {
	return g.current.Add(1)
}

func (g *connectionGeneration) Current() uint64 {
	return g.current.Load()
}

func (g *connectionGeneration) IsCurrent(gen uint64) bool {
	// The zero generation is the first connection attempt; once it is replaced by
	// any newer generation it becomes stale. Comparing equality (rather than
	// rejecting zero) keeps handlers from the very first connect working.
	return g.current.Load() == gen
}

// reconnectGate serialises reconnects for one login. Concurrent callers other than
// the one that acquires the gate return immediately without doing any work.
type reconnectGate struct {
	running atomic.Bool
}

func (g *reconnectGate) TryStart() bool {
	return g.running.CompareAndSwap(false, true)
}

func (g *reconnectGate) Finish() {
	g.running.Store(false)
}

func (g *reconnectGate) Running() bool {
	return g.running.Load()
}

// reconnectRunner performs a single reconnect hand-off for one login. It holds
// the serialisation gate, the ordered preparation steps and the connect callback,
// which makes the whole sequence controllable with fakes in tests.
type reconnectRunner struct {
	gate         *reconnectGate
	prepare      reconnectPreparation
	afterPrepare func()
	connect      func(ctx context.Context)
	log          zerolog.Logger
}

// Run executes the hand-off if no other reconnect is running. It returns false
// when the caller lost the race, in which case it has done nothing at all.
func (r *reconnectRunner) Run(ctx context.Context) bool {
	if !r.gate.TryStart() {
		return false
	}
	defer r.gate.Finish()
	r.run(ctx)
	return true
}

// run is the hand-off body assuming the gate is already held.
func (r *reconnectRunner) run(ctx context.Context) {
	r.prepare.Run(r.log)
	if r.afterPrepare != nil {
		r.afterPrepare()
	}
	if r.connect != nil {
		r.connect(ctx)
	}
}

// bridgeStateSender is the sink for outward bridge states. In production this is
// the login's BridgeStateQueue; tests substitute a controllable fake.
type bridgeStateSender interface {
	Send(status.BridgeState)
}

// connectionState keeps the two independent connection states (main Meta socket
// and the encrypted WhatsApp socket) and emits the merged worst-case state outward.
// The zero value is unusable; construct it with newConnectionState.
type connectionState struct {
	mu     sync.RWMutex
	meta   status.BridgeState
	wa     status.BridgeState
	sender bridgeStateSender
}

func newConnectionState(sender bridgeStateSender) *connectionState {
	return &connectionState{sender: sender}
}

// Meta returns the last state recorded for the main connection.
func (c *connectionState) Meta() status.BridgeState {
	if c == nil {
		return status.BridgeState{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.meta
}

// WA returns the last state recorded for the encrypted connection.
func (c *connectionState) WA() status.BridgeState {
	if c == nil {
		return status.BridgeState{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.wa
}

func (c *connectionState) snapshot() (meta, wa status.BridgeState) {
	if c == nil {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.meta, c.wa
}

// SetMeta records the main connection state and emits the merged state. The
// merged state (not the raw side state) is what goes outward: sending the raw
// encrypted state would let its error mask a healthy main connection. The send
// happens outside the lock because the state queue calls back into Fill.
func (c *connectionState) SetMeta(state status.BridgeState) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.meta = state
	wa := c.wa
	c.mu.Unlock()
	c.send(mergeBridgeStates(state, state, wa))
}

// SetWA records the encrypted connection state and emits the merged state.
func (c *connectionState) SetWA(state status.BridgeState) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.wa = state
	meta := c.meta
	c.mu.Unlock()
	c.send(mergeBridgeStates(meta, meta, state))
}

func (c *connectionState) send(state status.BridgeState) {
	if c.sender != nil {
		c.sender.Send(state)
	}
}

// Clear resets both connection states. It must be called as part of the reconnect
// hand-off so a new connection never inherits stale state.
func (c *connectionState) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.meta = status.BridgeState{}
	c.wa = status.BridgeState{}
	c.mu.Unlock()
}

// Fill merges the state being emitted with the recorded Meta and encrypted states.
func (c *connectionState) Fill(state status.BridgeState) status.BridgeState {
	if c == nil {
		return state
	}
	meta, wa := c.snapshot()
	return mergeBridgeStates(state, meta, wa)
}

// reconnectStateStore is the persisted cache of the Meta connection state.
// *metadb.MetaDB implements it in production; tests use a fake.
type reconnectStateStore interface {
	PutReconnectionState(ctx context.Context, loginID networkid.UserLoginID, state json.RawMessage) error
	DeleteReconnectionState(ctx context.Context, loginID networkid.UserLoginID) error
}

// reconnectPreparation is the ordered hand-off done before a reconnect starts:
// first the in-flight connect attempt and all timers are cancelled, then the
// in-memory connection state is cleared, and only then is the persisted cache
// deleted. Cancelling first prevents an old attempt or old timer from writing
// anything while the hand-off is in progress.
type reconnectPreparation struct {
	cancelConnectAttempt    func()
	cancelPeriodicReconnect func()
	cancelE2EEReconnect     func()
	clearConnectionState    func()
	clearCachedState        func() error
}

func (p reconnectPreparation) Run(log zerolog.Logger) {
	if p.cancelConnectAttempt != nil {
		p.cancelConnectAttempt()
	}
	if p.cancelPeriodicReconnect != nil {
		p.cancelPeriodicReconnect()
	}
	if p.cancelE2EEReconnect != nil {
		p.cancelE2EEReconnect()
	}
	if p.clearConnectionState != nil {
		p.clearConnectionState()
	}
	if p.clearCachedState != nil {
		if err := p.clearCachedState(); err != nil {
			log.Err(err).Msg("Failed to delete cached reconnection state for reconnect")
		}
	}
}

// reconnectStateSaveTimeout bounds the best-effort cache write. It is a var so
// tests can shrink it.
var reconnectStateSaveTimeout = 5 * time.Second

// saveReconnectStateBestEffort persists the connection state and never fails the
// caller. A cache write failure (or a hanging store) may only cost the ability to
// resume quickly, so it must not block or abort the disconnect path.
func saveReconnectStateBestEffort(
	ctx context.Context,
	store reconnectStateStore,
	loginID networkid.UserLoginID,
	state json.RawMessage,
	log *zerolog.Logger,
) {
	if store == nil || state == nil || isNilInterface(store) {
		return
	}
	saveCtx, cancel := context.WithTimeout(ctx, reconnectStateSaveTimeout)
	defer cancel()
	if err := store.PutReconnectionState(saveCtx, loginID, state); err != nil {
		log.Err(err).Msg("Failed to save reconnection state")
	} else {
		log.Debug().Msg("Saved reconnection state")
	}
}

// shouldSaveConnectionState reports whether the connection ended cleanly enough
// for its state to be reused by the next connect. If the initial table is still
// pending or any table is still unprocessed, replaying a cached state would
// duplicate or skip history, so the cache must not be written.
func shouldSaveConnectionState(initialTableHandled, pendingInitialTable bool, unhandledTables int32) bool {
	return initialTableHandled && !pendingInitialTable && unhandledTables <= 0
}

var bridgeStateSeverity = map[status.BridgeStateEvent]int{
	status.StateLoggedOut:           5,
	status.StateBadCredentials:      4,
	status.StateUnknownError:        3,
	status.StateTransientDisconnect: 2,
	status.StateConnecting:          1,
	status.StateConnected:           0,
}

func stateSeverity(evt status.BridgeStateEvent) int {
	if sev, ok := bridgeStateSeverity[evt]; ok {
		return sev
	}
	// An unrecognized/empty state is treated as the weakest, so a known state always
	// wins over it.
	return -1
}

func bridgeStateWorse(a, b status.BridgeState) status.BridgeState {
	if a.StateEvent == "" {
		return b
	}
	if stateSeverity(b.StateEvent) > stateSeverity(a.StateEvent) {
		return b
	}
	return a
}

// normalizeEncryptedState makes an E2EE connection failure safe to surface at the
// login level. The encrypted socket cannot invalidate the login's credentials by
// itself, so BAD_CREDENTIALS/LOGGED_OUT from it is downgraded to a normal error.
func normalizeEncryptedState(wa status.BridgeState) (failed bool, normalized status.BridgeState) {
	normalized = wa
	switch wa.StateEvent {
	case status.StateBadCredentials, status.StateLoggedOut:
		normalized.StateEvent = status.StateUnknownError
		if normalized.Error == "" {
			normalized.Error = WAConnectError
		}
		return true, normalized
	case status.StateUnknownError, status.StateTransientDisconnect:
		if normalized.Error == "" {
			normalized.Error = WAConnectError
		}
		return true, normalized
	default:
		return false, wa
	}
}

// isNilInterface detects an interface holding a typed nil pointer (for example a
// nil *metadb.MetaDB stored in a reconnectStateStore field).
func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

func copyStateInfo(info map[string]any) map[string]any {
	if len(info) == 0 {
		return nil
	}
	out := make(map[string]any, len(info))
	for k, v := range info {
		out[k] = v
	}
	return out
}

func mergeStateInfo(dst *status.BridgeState, src map[string]any) {
	if len(src) == 0 {
		return
	}
	if dst.Info == nil {
		dst.Info = make(map[string]any, len(src))
	}
	for k, v := range src {
		if _, exists := dst.Info[k]; !exists {
			dst.Info[k] = v
		}
	}
}

// mergeBridgeStates combines the state being emitted with the current Meta state
// and the encrypted (WhatsApp E2EE) state, exposing the worst state of the two
// connections. An encrypted-only failure is reported on top of a connected Meta
// state (error/message/info retained) instead of flipping the whole login into
// an error, and it can never turn the login into BAD_CREDENTIALS.
func mergeBridgeStates(incoming, storedMeta, wa status.BridgeState) status.BridgeState {
	meta := bridgeStateWorse(incoming, storedMeta)
	waFailed, waState := normalizeEncryptedState(wa)
	if !waFailed {
		return meta
	}

	// While the main connection is still coming up, an encrypted-side failure must
	// not make the whole login look broken: keep CONNECTING and only carry the error.
	if meta.StateEvent == status.StateConnected || meta.StateEvent == status.StateConnecting || meta.StateEvent == "" {
		if meta.StateEvent == "" {
			meta.StateEvent = status.StateConnecting
		}
		meta.Error = waState.Error
		meta.Message = waState.Message
		mergeStateInfo(&meta, waState.Info)
		return meta
	}

	// Both sides are unhealthy: report whichever state is worse, but keep the error
	// information from both so nothing is silently lost.
	if stateSeverity(waState.StateEvent) > stateSeverity(meta.StateEvent) {
		merged := waState
		merged.Info = copyStateInfo(waState.Info)
		mergeStateInfo(&merged, meta.Info)
		return merged
	}
	mergeStateInfo(&meta, waState.Info)
	if meta.Error == "" {
		meta.Error = waState.Error
	}
	return meta
}

// bridgeStateSenderFunc adapts a method value to bridgeStateSender.
type bridgeStateSenderFunc func(status.BridgeState)

func (f bridgeStateSenderFunc) Send(state status.BridgeState) {
	f(state)
}
