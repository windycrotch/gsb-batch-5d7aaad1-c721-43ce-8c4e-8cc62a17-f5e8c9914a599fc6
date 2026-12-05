package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mozilla-ai/mcpd/internal/config"
	configcontext "github.com/mozilla-ai/mcpd/internal/context"
	"github.com/mozilla-ai/mcpd/internal/domain"
	domainerrors "github.com/mozilla-ai/mcpd/internal/errors"
	"github.com/mozilla-ai/mcpd/internal/runtime"
)

// This file covers the transactional reload contract (acceptance A1-A8):
//   - TestReloadServers_Success_ConvergesFourChangeTypes: A1
//   - TestReloadServers_RestartStartFailure_RollsBackAndRetries: A2 + A3
//   - TestReloadServers_RollbackFailure_ReportsUnavailable: A6
//   - TestReloadServers_StopPhaseFailure_RollsBack: stop-phase rollback
//   - TestReloadServers_ValidationFailure_ChangesNothing: invalid config
//   - TestClientManager_LeasePinsConnectionAcrossHandoff: lease primitive (A5)
//   - TestReloadServers_InFlightToolCallPinsOldConnection: A5 deterministic drain
//   - TestReloadServers_HealthChecksDuringReloadDoNotPollute: A4 concurrency
//   - TestReloadServers_ToolCallsDuringReloadRouteToLiveConnection: A5 over HTTP
//   - TestDaemon_HealthCheckLoop_RecordsOKWithoutReload: A7 baseline
//
// Every scenario drives the real (*Daemon).ReloadServers entry point against a
// real ClientManager and HealthTracker; only the MCP client and the server
// startup step are replaced with locally constructed fakes.

// errReloadScriptedStart is the sentinel failure injected by the scripted starter.
var errReloadScriptedStart = errors.New("scripted MCP server start failure")

const (
	reloadGenOld = "old"
	reloadGenNew = "new"
)

// reloadGeneration classifies a test server configuration by its package version
// marker: a "@2" major version is the incoming (new) generation, everything
// else the old one.
func reloadGeneration(srv runtime.Server) string {
	if strings.Contains(srv.Package, "@2") {
		return reloadGenNew
	}

	return reloadGenOld
}

// reloadTestServer builds a runtime.Server with an empty execution context,
// matching the shape used throughout the daemon tests.
func reloadTestServer(name, pkg string, tools ...string) runtime.Server {
	return runtime.Server{
		ServerEntry: config.ServerEntry{
			Name:    name,
			Package: pkg,
			Tools:   tools,
		},
		ServerExecutionContext: configcontext.ServerExecutionContext{},
	}
}

func reloadNameStrings(names []domain.ServerName) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name.String())
	}

	return out
}

// reloadCallGate lets a fake CallTool block until the test releases it, so a
// test can hold an in-flight request on the old connection across a handoff.
type reloadCallGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newReloadCallGate() *reloadCallGate {
	return &reloadCallGate{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *reloadCallGate) enter() {
	g.once.Do(func() { close(g.entered) })
}

// reloadFakeClient is an instrumented client.MCPClient. It reuses the existing
// mockMCPClientWithBehavior for the full interface surface and overrides the
// methods the reload scenarios care about.
type reloadFakeClient struct {
	*mockMCPClientWithBehavior

	id string

	mu              sync.Mutex
	pingCount       int
	pingErr         error
	callCount       int
	callsAfterClose int
	closed          bool
	closeDelay      time.Duration

	// callGate optionally blocks CallTool on its release channel.
	callGate *reloadCallGate
}

func newReloadFakeClient(id string) *reloadFakeClient {
	return &reloadFakeClient{
		mockMCPClientWithBehavior: newMockMCPClientWithBehavior(0, nil),
		id:                        id,
	}
}

func (c *reloadFakeClient) Ping(_ context.Context) error {
	c.mu.Lock()
	c.pingCount++
	pingErr := c.pingErr
	closed := c.closed
	c.mu.Unlock()

	if closed {
		return errors.New("ping on closed client " + c.id)
	}

	return pingErr
}

func (c *reloadFakeClient) CallTool(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	if c.closed {
		c.callsAfterClose++
		c.mu.Unlock()

		return nil, fmt.Errorf("call on closed client %s", c.id)
	}

	c.callCount++
	gate := c.callGate
	c.mu.Unlock()

	if gate != nil {
		gate.enter()
		select {
		case <-gate.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			mcp.TextContent{Type: mcp.ContentTypeText, Text: "ok:" + c.id + ":" + request.Params.Name},
		},
	}, nil
}

func (c *reloadFakeClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}

	c.closed = true
	delay := c.closeDelay
	c.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}

	return nil
}

func (c *reloadFakeClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *reloadFakeClient) stats() (pings, calls, callsAfterClose int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pingCount, c.callCount, c.callsAfterClose
}

// reloadBlock makes one new-generation start block inside the reload's
// lifecycle handoff until the test releases it.
type reloadBlock struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newReloadBlock() *reloadBlock {
	return &reloadBlock{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

// reloadStartAttempt records one invocation of the scripted starter.
type reloadStartAttempt struct {
	name       string
	generation string
	client     *reloadFakeClient
}

// reloadStarter is the test replacement for Daemon.startMCPServer. It registers
// fake clients with the real managers exactly as startMCPServer does on success.
type reloadStarter struct {
	d *Daemon

	mu       sync.Mutex
	seq      int
	attempts []reloadStartAttempt
	latest   map[string]*reloadFakeClient

	failNew        map[string]bool
	failOldRestore map[string]bool
	blocks         map[string]*reloadBlock
}

func newReloadStarter(d *Daemon) *reloadStarter {
	return &reloadStarter{
		d:              d,
		latest:         make(map[string]*reloadFakeClient),
		failNew:        make(map[string]bool),
		failOldRestore: make(map[string]bool),
		blocks:         make(map[string]*reloadBlock),
	}
}

// start is the Daemon.startServerFn seam.
func (s *reloadStarter) start(ctx context.Context, srv runtime.Server) error {
	key := srv.Name().Key()
	generation := reloadGeneration(srv)

	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("%s/%s#%d", srv.Name().String(), generation, s.seq)
	client := newReloadFakeClient(id)
	s.attempts = append(s.attempts, reloadStartAttempt{
		name:       srv.Name().String(),
		generation: generation,
		client:     client,
	})
	fail := (generation == reloadGenNew && s.failNew[key]) ||
		(generation == reloadGenOld && s.failOldRestore[key])
	block := s.blocks[key]
	s.mu.Unlock()

	if block != nil && generation == reloadGenNew {
		block.once.Do(func() { close(block.started) })
		select {
		case <-block.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if fail {
		// Mirror startMCPServer's cleanup of a client whose initialization failed.
		_ = client.Close()
		return fmt.Errorf("%w: %s (%s generation)", errReloadScriptedStart, srv.Name(), generation)
	}

	// Register through the real managers, same tail as startMCPServer.
	s.d.clientManager.Add(srv.Name(), client, srv.AllowedTools())
	s.d.healthTracker.Add(srv.Name())

	s.mu.Lock()
	s.latest[key] = client
	s.mu.Unlock()

	return nil
}

func (s *reloadStarter) attemptsFor(name, generation string) []reloadStartAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []reloadStartAttempt
	for _, attempt := range s.attempts {
		if attempt.name == name && attempt.generation == generation {
			out = append(out, attempt)
		}
	}

	return out
}

func (s *reloadStarter) latestClient(key string) *reloadFakeClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest[key]
}

func (s *reloadStarter) allClients() []*reloadFakeClient {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]*reloadFakeClient, 0, len(s.attempts))
	for _, attempt := range s.attempts {
		out = append(out, attempt.client)
	}

	return out
}

// reloadHarness wires a real Daemon (with real managers) to the scripted starter.
type reloadHarness struct {
	t       *testing.T
	d       *Daemon
	starter *reloadStarter
	manager *ClientManager
	tracker *HealthTracker
}

func newReloadHarness(t *testing.T, oldServers []runtime.Server) *reloadHarness {
	t.Helper()

	manager := NewClientManager()

	names := make([]domain.ServerName, 0, len(oldServers))
	for _, srv := range oldServers {
		names = append(names, srv.Name())
	}

	tracker := NewHealthTracker(names)

	d := &Daemon{
		logger:                    hclog.NewNullLogger(),
		clientManager:             manager,
		healthTracker:             tracker,
		runtimeServers:            oldServers,
		clientInitTimeout:         5 * time.Second,
		clientShutdownTimeout:     2 * time.Second,
		clientHealthCheckTimeout:  time.Second,
		clientHealthCheckInterval: 10 * time.Millisecond,
	}

	starter := newReloadStarter(d)
	d.startServerFn = starter.start

	return &reloadHarness{
		t:       t,
		d:       d,
		starter: starter,
		manager: manager,
		tracker: tracker,
	}
}

// seed registers an old-generation fake client and records a healthy status,
// standing in for a daemon that has already started the old configuration.
func (h *reloadHarness) seed(name, clientID string, tools ...string) *reloadFakeClient {
	h.t.Helper()

	client := newReloadFakeClient(clientID)
	allowed := make([]domain.ToolName, 0, len(tools))
	for _, tool := range tools {
		allowed = append(allowed, domain.ToolName(tool))
	}

	h.manager.Add(domain.ServerName(name), client, allowed)
	h.tracker.Add(domain.ServerName(name))

	latency := 5 * time.Millisecond
	require.NoError(h.t, h.tracker.Update(domain.ServerName(name), domain.HealthStatusOK, &latency))

	return client
}

func (h *reloadHarness) healthStatus(name string) domain.HealthStatus {
	h.t.Helper()
	record, err := h.tracker.Status(domain.ServerName(name))
	require.NoError(h.t, err)
	return record.Status
}

// recordingHealthTracker wraps the real tracker and records every Update/Remove
// so a concurrency test can prove no restart-induced bad status was ever written.
type recordingHealthTracker struct {
	*HealthTracker

	mu      sync.Mutex
	updates []recordedHealthUpdate
	removes []domain.ServerName
}

type recordedHealthUpdate struct {
	name   domain.ServerName
	status domain.HealthStatus
}

func newRecordingHealthTracker(inner *HealthTracker) *recordingHealthTracker {
	return &recordingHealthTracker{HealthTracker: inner}
}

func (r *recordingHealthTracker) Update(name domain.ServerName, status domain.HealthStatus, latency *time.Duration) error {
	r.mu.Lock()
	r.updates = append(r.updates, recordedHealthUpdate{name: name, status: status})
	r.mu.Unlock()

	return r.HealthTracker.Update(name, status, latency)
}

func (r *recordingHealthTracker) Remove(name domain.ServerName) {
	r.mu.Lock()
	r.removes = append(r.removes, name)
	r.mu.Unlock()

	r.HealthTracker.Remove(name)
}

func (r *recordingHealthTracker) updateStatuses() []recordedHealthUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedHealthUpdate(nil), r.updates...)
}

func (r *recordingHealthTracker) removedNames() []domain.ServerName {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.ServerName(nil), r.removes...)
}

// waitForCondition polls a predicate with the test's deadline.
func waitForCondition(t *testing.T, timeout, interval time.Duration, fn func() bool, msg string) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}

		time.Sleep(interval)
	}

	t.Fatal(msg)
}

// A1: one successful reload converges all four diff classes at once.
func TestReloadServers_Success_ConvergesFourChangeTypes(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "keep_tool"),
		reloadTestServer("tools", "uvx::tools@1.0.0", "t1", "t2"),
		reloadTestServer("restart", "uvx::restart@1.0.0", "ping"),
		reloadTestServer("gone", "uvx::gone@1.0.0", "g1"),
	}
	newConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "keep_tool"),
		reloadTestServer("tools", "uvx::tools@1.0.0", "t1", "t2", "t3"),
		reloadTestServer("restart", "uvx::restart@2.0.0", "ping"),
		reloadTestServer("added", "uvx::added@2.0.0", "a1"),
		// "gone" is absent: deleted.
	}

	h := newReloadHarness(t, oldConfig)

	keepOld := h.seed("keep", "keep-old", "keep_tool")
	toolsOld := h.seed("tools", "tools-old", "t1", "t2")
	restartOld := h.seed("restart", "restart-old", "ping")
	goneOld := h.seed("gone", "gone-old", "g1")

	keepHealthBefore, err := h.tracker.Status("keep")
	require.NoError(t, err)
	toolsHealthBefore, err := h.tracker.Status("tools")
	require.NoError(t, err)

	// The real public reload entry.
	require.NoError(t, h.d.ReloadServers(context.Background(), newConfig))

	// The new configuration is now the committed baseline.
	require.Equal(t, newConfig, h.d.runtimeServers)

	// Externally visible server set matches the new configuration.
	assert.ElementsMatch(t,
		[]string{"keep", "tools", "restart", "added"},
		reloadNameStrings(h.manager.List()))

	// Unchanged: same connection and untouched health history.
	keepCurrent, ok := h.manager.Client("keep")
	require.True(t, ok)
	assert.Same(t, keepOld, keepCurrent)
	keepHealthAfter, err := h.tracker.Status("keep")
	require.NoError(t, err)
	assert.Equal(t, keepHealthBefore, keepHealthAfter, "preserved server health record must not be cleared")

	// Tools-only: same connection, whitelist updated in place, health history kept.
	toolsCurrent, ok := h.manager.Client("tools")
	require.True(t, ok)
	assert.Same(t, toolsOld, toolsCurrent, "tools-only change must not replace the connection")
	toolsNow, ok := h.manager.Tools("tools")
	require.True(t, ok)
	assert.Equal(t, []domain.ToolName{"t1", "t2", "t3"}, toolsNow)
	toolsHealthAfter, err := h.tracker.Status("tools")
	require.NoError(t, err)
	assert.Equal(t, toolsHealthBefore, toolsHealthAfter, "tools-only server health record must be preserved")

	// Restart: connection object replaced and the old client closed.
	restartCurrent, ok := h.manager.Client("restart")
	require.True(t, ok)
	assert.NotSame(t, restartOld, restartCurrent)
	assert.True(t, restartOld.isClosed(), "old restart client must be closed")
	restartNew := h.starter.latestClient("restart")
	require.NotNil(t, restartNew)
	assert.Same(t, restartNew, restartCurrent)
	assert.Contains(t, restartNew.id, reloadGenNew)

	// Removed: gone from manager and health tracker, old client closed.
	_, ok = h.manager.Client("gone")
	assert.False(t, ok, "removed server must leave the client manager")
	assert.True(t, goneOld.isClosed())
	_, err = h.tracker.Status("gone")
	require.ErrorIs(t, err, domainerrors.ErrHealthNotTracked)

	// Added: registered with a fresh health record.
	addedCurrent, ok := h.manager.Client("added")
	require.True(t, ok)
	assert.NotNil(t, addedCurrent)
	addedHealth, err := h.tracker.Status("added")
	require.NoError(t, err)
	assert.Equal(t, domain.HealthStatusUnknown, addedHealth.Status)

	// Only the restart and added servers were started; keep/tools/gone were not.
	assert.Len(t, h.starter.attemptsFor("restart", reloadGenNew), 1)
	assert.Len(t, h.starter.attemptsFor("added", reloadGenNew), 1)
	assert.Empty(t, h.starter.attemptsFor("keep", reloadGenNew))
	assert.Empty(t, h.starter.attemptsFor("tools", reloadGenNew))
	assert.Empty(t, h.starter.attemptsFor("gone", reloadGenNew))

	// A health sweep over the new client set records OK against the new connections.
	require.NoError(t, h.d.pingAllServers(context.Background(), time.Second))

	for _, name := range []string{"keep", "tools", "restart", "added"} {
		assert.Equal(t, domain.HealthStatusOK, h.healthStatus(name), "health for %s", name)
	}

	pings, _, _ := restartNew.stats()
	assert.GreaterOrEqual(t, pings, 1, "replaced server health must come from the new connection")
}

// A2 + A3: a restart start failure aborts the reload, rolls every applied
// change back to the old state, and a second identical reload retries the server.
func TestReloadServers_RestartStartFailure_RollsBackAndRetries(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "keep_tool"),
		reloadTestServer("tools", "uvx::tools@1.0.0", "t1", "t2"),
		reloadTestServer("aaa-good", "uvx::aaa@1.0.0", "ping"),
		reloadTestServer("zzz-bad", "uvx::bad@1.0.0", "ping"),
		reloadTestServer("gone", "uvx::gone@1.0.0", "g1"),
	}
	newConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "keep_tool"),
		reloadTestServer("tools", "uvx::tools@1.0.0", "t1", "t2", "t3"),
		reloadTestServer("aaa-good", "uvx::aaa@2.0.0", "ping"),
		reloadTestServer("zzz-bad", "uvx::bad@2.0.0", "ping"),
		reloadTestServer("added", "uvx::added@1.0.0", "a1"),
		// "gone" removed.
	}

	h := newReloadHarness(t, oldConfig)

	keepOld := h.seed("keep", "keep-old", "keep_tool")
	toolsOld := h.seed("tools", "tools-old", "t1", "t2")
	aaaOld := h.seed("aaa-good", "aaa-old", "ping")
	badOld := h.seed("zzz-bad", "bad-old", "ping")
	goneOld := h.seed("gone", "gone-old", "g1")

	healthBefore := make(map[string]domain.ServerHealth)
	for _, name := range []string{"keep", "tools", "aaa-good", "zzz-bad", "gone"} {
		record, err := h.tracker.Status(domain.ServerName(name))
		require.NoError(t, err)
		healthBefore[name] = record
	}

	// The zzz-bad new-generation start fails. Sorted order makes aaa-good
	// restart first (and succeed), so rollback must restore it too.
	h.starter.failNew["zzz-bad"] = true

	// First reload: failure + full rollback.
	err := h.d.ReloadServers(context.Background(), newConfig)
	require.Error(t, err)

	var reloadErr *ReloadError
	require.ErrorAs(t, err, &reloadErr)
	assert.True(t, reloadErr.RolledBack, "rollback should fully restore the old state: %+v", reloadErr)
	assert.Empty(t, reloadErr.Unavailable)
	require.ErrorIs(t, err, errReloadScriptedStart, "the original start failure must be reachable via errors.Is")
	assert.Contains(t, err.Error(), "zzz-bad")

	// The committed baseline stays the old configuration, enabling retry.
	require.Equal(t, oldConfig, h.d.runtimeServers)

	// The public server set is exactly the old one.
	assert.ElementsMatch(t,
		[]string{"keep", "tools", "aaa-good", "zzz-bad", "gone"},
		reloadNameStrings(h.manager.List()))
	_, addedExists := h.manager.Client("added")
	assert.False(t, addedExists, "the never-started added server must not appear after rollback")

	// Unchanged server keeps its connection and exact health record.
	keepCurrent, ok := h.manager.Client("keep")
	require.True(t, ok)
	assert.Same(t, keepOld, keepCurrent)
	keepAfter, err := h.tracker.Status("keep")
	require.NoError(t, err)
	assert.Equal(t, healthBefore["keep"], keepAfter)

	// Tools-only server keeps its connection and its OLD whitelist.
	toolsCurrent, ok := h.manager.Client("tools")
	require.True(t, ok)
	assert.Same(t, toolsOld, toolsCurrent)
	toolsNow, ok := h.manager.Tools("tools")
	require.True(t, ok)
	assert.Equal(t, []domain.ToolName{"t1", "t2"}, toolsNow, "tool whitelist must be reverted on rollback")
	toolsAfter, err := h.tracker.Status("tools")
	require.NoError(t, err)
	assert.Equal(t, healthBefore["tools"], toolsAfter)

	// aaa-good had restarted onto the new config before the failure; rollback
	// must close that new client and restore the old configuration serving.
	aaaNewAttempts := h.starter.attemptsFor("aaa-good", reloadGenNew)
	require.Len(t, aaaNewAttempts, 1)
	aaaNewClient := aaaNewAttempts[0].client
	assert.True(t, aaaNewClient.isClosed(), "new-config client for the rolled-back restart must be closed")
	assert.True(t, aaaOld.isClosed(), "the pre-reload aaa-good client was stopped by the restart")

	aaaRestored := h.starter.latestClient("aaa-good")
	require.NotNil(t, aaaRestored)
	assert.Contains(t, aaaRestored.id, reloadGenOld)
	aaaCurrent, ok := h.manager.Client("aaa-good")
	require.True(t, ok)
	assert.Same(t, aaaRestored, aaaCurrent)
	assert.False(t, aaaRestored.isClosed())
	aaaAfter, err := h.tracker.Status("aaa-good")
	require.NoError(t, err)
	assert.Equal(t, healthBefore["aaa-good"], aaaAfter, "health must return to the pre-reload record")

	// zzz-bad: the failed new start is gone and the old config is serving again.
	assert.True(t, badOld.isClosed(), "the pre-reload client was stopped by the restart attempt")
	badRestored := h.starter.latestClient("zzz-bad")
	require.NotNil(t, badRestored)
	assert.Contains(t, badRestored.id, reloadGenOld)
	badCurrent, ok := h.manager.Client("zzz-bad")
	require.True(t, ok, "failed restart server must be serving the old config after rollback")
	assert.Same(t, badRestored, badCurrent)
	badAfter, err := h.tracker.Status("zzz-bad")
	require.NoError(t, err)
	assert.Equal(t, healthBefore["zzz-bad"], badAfter, "health state must match the pre-reload value")
	assert.Equal(t, domain.HealthStatusOK, badAfter.Status)

	// gone was removed by the forward phase and is restored by starting old config.
	assert.True(t, goneOld.isClosed())
	goneRestored := h.starter.latestClient("gone")
	require.NotNil(t, goneRestored)
	goneCurrent, ok := h.manager.Client("gone")
	require.True(t, ok)
	assert.Same(t, goneRestored, goneCurrent)
	goneAfter, err := h.tracker.Status("gone")
	require.NoError(t, err)
	assert.Equal(t, healthBefore["gone"], goneAfter)

	// The health query surface lists exactly the old servers, all healthy.
	healthList := h.tracker.List()
	require.Len(t, healthList, 5)
	for _, record := range healthList {
		assert.Equal(t, domain.HealthStatusOK, record.Status, "restored %s", record.Name)
	}

	// A3: the same new configuration is reloaded. Because the baseline never
	// advanced, zzz-bad is categorized as a restart again and its new start is
	// attempted a second time, failing and rolling back once more.
	err = h.d.ReloadServers(context.Background(), newConfig)
	require.Error(t, err)

	var secondReloadErr *ReloadError
	require.ErrorAs(t, err, &secondReloadErr)
	assert.True(t, secondReloadErr.RolledBack)

	newBadAttempts := h.starter.attemptsFor("zzz-bad", reloadGenNew)
	assert.Len(t, newBadAttempts, 2, "the second reload must retry the failed server")

	// After the second rollback the old configuration still serves and the
	// baseline is still the old config (so a future reload keeps retrying).
	require.Equal(t, oldConfig, h.d.runtimeServers)
	badCurrent2, ok := h.manager.Client("zzz-bad")
	require.True(t, ok)
	assert.Same(t, h.starter.latestClient("zzz-bad"), badCurrent2)
	assert.Equal(t, domain.HealthStatusOK, h.healthStatus("zzz-bad"))
}

// A6: when rollback itself cannot restore a server, the returned error names
// the unavailable server explicitly.
func TestReloadServers_RollbackFailure_ReportsUnavailable(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "k"),
		reloadTestServer("bad", "uvx::bad@1.0.0", "ping"),
	}
	newConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "k"),
		reloadTestServer("bad", "uvx::bad@2.0.0", "ping"),
	}

	h := newReloadHarness(t, oldConfig)
	keepOld := h.seed("keep", "keep-old", "k")
	h.seed("bad", "bad-old", "ping")

	// Forward new-config start fails; the rollback restore of the OLD config
	// also fails.
	h.starter.failNew["bad"] = true
	h.starter.failOldRestore["bad"] = true

	err := h.d.ReloadServers(context.Background(), newConfig)
	require.Error(t, err)

	var reloadErr *ReloadError
	require.ErrorAs(t, err, &reloadErr)
	assert.False(t, reloadErr.RolledBack)
	assert.Contains(t, reloadErr.Unavailable, domain.ServerName("bad"))
	assert.Contains(t, err.Error(), "bad", "caller-facing error must name the unavailable server")
	assert.NotEmpty(t, reloadErr.RollbackErrors)

	// The unrecoverable server is absent from both public surfaces.
	_, ok := h.manager.Client("bad")
	assert.False(t, ok)
	_, statusErr := h.tracker.Status("bad")
	require.ErrorIs(t, statusErr, domainerrors.ErrHealthNotTracked)

	// The unaffected server keeps serving and its connection is untouched.
	keepCurrent, ok := h.manager.Client("keep")
	require.True(t, ok)
	assert.Same(t, keepOld, keepCurrent)
	assert.Equal(t, domain.HealthStatusOK, h.healthStatus("keep"))

	// The baseline still reflects the last known-good configuration so a later
	// reload retries the bad server instead of treating it as converged.
	require.Equal(t, oldConfig, h.d.runtimeServers)
}

// Stop-phase failure: a removed server whose close times out aborts the reload;
// rollback restores the old configuration through the starter.
func TestReloadServers_StopPhaseFailure_RollsBack(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("slow-stop", "uvx::slow@1.0.0", "x"),
	}

	h := newReloadHarness(t, oldConfig)
	h.d.clientShutdownTimeout = 80 * time.Millisecond

	slowOld := h.seed("slow-stop", "slow-old", "x")
	slowOld.closeDelay = 400 * time.Millisecond

	// New configuration removes the only server.
	err := h.d.ReloadServers(context.Background(), []runtime.Server{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stop within timeout")

	var reloadErr *ReloadError
	require.ErrorAs(t, err, &reloadErr)
	assert.True(t, reloadErr.RolledBack, "rollback restarts the old config even after a stop timeout: %+v", reloadErr)

	// The timed-out client was detached and its Close is still finishing; the
	// rollback brought the old configuration back on a fresh connection.
	assert.True(t, slowOld.isClosed())
	restored := h.starter.latestClient("slow-stop")
	require.NotNil(t, restored)
	current, ok := h.manager.Client("slow-stop")
	require.True(t, ok)
	assert.Same(t, restored, current)
	assert.Equal(t, domain.HealthStatusOK, h.healthStatus("slow-stop"))
	require.Equal(t, oldConfig, h.d.runtimeServers)
}

// Validation failure happens before any state change.
func TestReloadServers_ValidationFailure_ChangesNothing(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("good", "uvx::good@1.0.0", "tool"),
	}
	h := newReloadHarness(t, oldConfig)
	goodOld := h.seed("good", "good-old", "tool")

	badNew := reloadTestServer("bad-cfg", "uvx::bad@1.0.0", "tool")
	badNew.RequiredEnvVars = []string{"MISSING_REQUIRED_ENV"}

	err := h.d.ReloadServers(context.Background(), []runtime.Server{badNew})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server validation failed")

	require.Equal(t, oldConfig, h.d.runtimeServers)
	current, ok := h.manager.Client("good")
	require.True(t, ok)
	assert.Same(t, goodOld, current)
	assert.Empty(t, h.starter.attempts, "no startup step may run after validation failure")
	assert.ElementsMatch(t, []string{"good"}, reloadNameStrings(h.manager.List()))
}

// The lease primitive pins a connection against a concurrent handoff.
func TestClientManager_LeasePinsConnectionAcrossHandoff(t *testing.T) {
	t.Parallel()

	cm := NewClientManager()
	client := newReloadFakeClient("lease-old")
	cm.Add("srv", client, []domain.ToolName{"t"})

	lease, ok := cm.AcquireLease(domain.ServerName("srv"))
	require.True(t, ok)
	require.Equal(t, []domain.ToolName{"t"}, lease.Tools())
	assert.Same(t, client, lease.Client())

	entered := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- cm.WithKeyWriteLock("srv", func() error {
			close(entered)
			return nil
		})
	}()

	select {
	case <-entered:
		t.Fatal("lifecycle write lock was acquired while a lease was held")
	case <-time.After(80 * time.Millisecond):
	}

	lease.Release()
	// Releasing twice must be safe.
	lease.Release()

	select {
	case err := <-writeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("write lock did not complete after lease release")
	}

	cm.Remove("srv")
	_, ok = cm.AcquireLease(domain.ServerName("srv"))
	assert.False(t, ok, "lease for a removed server must not be granted")
}

// A5 deterministic drain: a tool call in flight on the old connection holds a
// lease; the reload handoff must wait for it, and the call must succeed on the
// old (not yet closed) connection.
func TestReloadServers_InFlightToolCallPinsOldConnection(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{reloadTestServer("restart", "uvx::restart@1.0.0", "ping")}
	newConfig := []runtime.Server{reloadTestServer("restart", "uvx::restart@2.0.0", "ping")}

	h := newReloadHarness(t, oldConfig)
	gate := newReloadCallGate()
	oldC := h.seed("restart", "restart-old", "ping")
	oldC.callGate = gate

	callErr := make(chan error, 1)
	callText := make(chan string, 1)
	go func() {
		lease, ok := h.manager.AcquireLease(domain.ServerName("restart"))
		if !ok {
			callErr <- errors.New("lease not granted")
			return
		}
		defer lease.Release()

		result, err := lease.Client().CallTool(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "ping"},
		})
		if err != nil {
			callErr <- err
			return
		}

		if text, ok := result.Content[0].(mcp.TextContent); ok {
			callText <- text.Text
		}

		callErr <- nil
	}()

	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight tool call never started")
	}

	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- h.d.ReloadServers(context.Background(), newConfig)
	}()

	// The reload must be blocked at the handoff while the call is in flight.
	select {
	case err := <-reloadDone:
		t.Fatalf("reload completed while the old call was in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	assert.False(t, oldC.isClosed(), "old connection must stay open until in-flight calls drain")

	// Let the call finish; its lease release unblocks the handoff.
	close(gate.release)

	select {
	case err := <-callErr:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight call did not finish")
	}

	select {
	case text := <-callText:
		assert.Contains(t, text, "restart-old", "the call must have landed on the old connection")
	case <-time.After(time.Second):
		t.Fatal("call result text missing")
	}

	select {
	case err := <-reloadDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not complete after the in-flight call released its lease")
	}

	waitForCondition(t, 2*time.Second, 20*time.Millisecond, oldC.isClosed, "old client was not closed after handoff")

	_, _, callsAfterClose := oldC.stats()
	assert.Equal(t, 0, callsAfterClose, "no call may hit a closed client")

	newC := h.starter.latestClient("restart")
	require.NotNil(t, newC)
	assert.False(t, newC.isClosed())

	current, ok := h.manager.Client("restart")
	require.True(t, ok)
	assert.Same(t, newC, current)
}

// A4: the background health loop runs concurrently with a slow restart handoff.
// No health record for the restarted server may be written with a bad status,
// preserved servers keep their records, and the replaced server's final record
// comes from the new connection.
func TestReloadServers_HealthChecksDuringReloadDoNotPollute(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "k"),
		reloadTestServer("restart", "uvx::restart@1.0.0", "ping"),
	}
	newConfig := []runtime.Server{
		reloadTestServer("keep", "uvx::keep@1.0.0", "k"),
		reloadTestServer("restart", "uvx::restart@2.0.0", "ping"),
	}

	h := newReloadHarness(t, oldConfig)
	keepOldClient := h.seed("keep", "keep-old", "k")
	restartOld := h.seed("restart", "restart-old", "ping")

	recorder := newRecordingHealthTracker(h.tracker)
	h.d.healthTracker = recorder

	// Run the real background health loop at a short interval.
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()

	loopDone := make(chan error, 1)
	go func() {
		loopDone <- h.d.healthCheckLoop(loopCtx, 5*time.Millisecond, 2*time.Second)
	}()

	// Wait until the loop has performed several recorded checks on both servers.
	waitForCondition(t, 3*time.Second, 20*time.Millisecond, func() bool {
		var restartUpdates, keepUpdates int
		for _, u := range recorder.updateStatuses() {
			switch u.name {
			case "restart":
				restartUpdates++
			case "keep":
				keepUpdates++
			}
		}
		return restartUpdates >= 2 && keepUpdates >= 2
	}, "health loop did not start recording")

	block := newReloadBlock()
	h.starter.blocks["restart"] = block

	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- h.d.ReloadServers(context.Background(), newConfig)
	}()

	select {
	case <-block.started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked restart start never entered")
	}

	// Hold the handoff open while the health loop ticks and extra direct sweeps run.
	go func() {
		_ = h.d.pingAllServers(loopCtx, time.Second)
	}()
	go func() {
		_ = h.d.pingAllServers(loopCtx, time.Second)
	}()

	time.Sleep(250 * time.Millisecond)
	close(block.release)

	select {
	case err := <-reloadDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("reload did not complete")
	}

	cancelLoop()
	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("health loop did not stop")
	}

	// No health update anywhere during the whole run recorded a failure status:
	// the lifecycle lease prevented pings against the closing old connection.
	for _, update := range recorder.updateStatuses() {
		assert.Equal(t, domain.HealthStatusOK, update.status,
			"health pollution for %s: unexpected status %s", update.name, update.status)
	}

	// The preserved server was never removed and stays healthy on its old connection.
	for _, name := range recorder.removedNames() {
		assert.NotEqual(t, domain.ServerName("keep"), name, "preserved server health history must not be removed")
	}

	keepCurrent, ok := h.manager.Client("keep")
	require.True(t, ok)
	assert.Same(t, keepOldClient, keepCurrent)
	assert.Equal(t, domain.HealthStatusOK, h.healthStatus("keep"))

	// The replaced server was removed exactly once by the forward handoff and
	// its final health record is OK from the new connection.
	var restartRemoves int
	for _, name := range recorder.removedNames() {
		if name == "restart" {
			restartRemoves++
		}
	}
	assert.Equal(t, 1, restartRemoves)
	assert.True(t, restartOld.isClosed())

	require.NoError(t, h.d.pingAllServers(context.Background(), time.Second))
	assert.Equal(t, domain.HealthStatusOK, h.healthStatus("restart"))

	restartNew := h.starter.latestClient("restart")
	require.NotNil(t, restartNew)
	newPings, _, _ := restartNew.stats()
	assert.GreaterOrEqual(t, newPings, 1, "new connection must have been pinged after the swap")

	current, ok := h.manager.Client("restart")
	require.True(t, ok)
	assert.Same(t, restartNew, current)
}

// A5 over the real HTTP API: concurrent tool-call requests during a blocked
// restart handoff must all succeed (or get an explicit unavailable error) and
// must never be recorded as calls against a closed client.
func TestReloadServers_ToolCallsDuringReloadRouteToLiveConnection(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{reloadTestServer("restart", "uvx::restart@1.0.0", "ping")}
	newConfig := []runtime.Server{reloadTestServer("restart", "uvx::restart@2.0.0", "ping")}

	h := newReloadHarness(t, oldConfig)
	oldC := h.seed("restart", "restart-old", "ping")

	// Real API server backed by the same managers the daemon reloads.
	apiSrv, err := NewAPIServer(APIDependencies{
		Addr:          "127.0.0.1:0",
		ClientManager: h.manager,
		HealthTracker: h.tracker,
		Logger:        h.d.logger,
	}, WithToolCallTimeout(5*time.Second))
	require.NoError(t, err)

	handler, prefix, err := apiSrv.handler(context.Background())
	require.NoError(t, err)

	ts := httptest.NewServer(handler)
	defer ts.Close()

	httpClient := &http.Client{Timeout: 10 * time.Second}
	callURL := ts.URL + prefix + "/servers/restart/tools/ping"

	postCall := func() (int, string, error) {
		req, err := http.NewRequest(http.MethodPost, callURL, bytes.NewReader([]byte(`{}`)))
		if err != nil {
			return 0, "", err
		}

		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return resp.StatusCode, "", err
		}

		return resp.StatusCode, string(body), nil
	}

	// Warm-up call lands on the old connection through the real HTTP route and
	// the lease-aware handler.
	status, body, err := postCall()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, "restart-old")

	block := newReloadBlock()
	h.starter.blocks["restart"] = block

	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- h.d.ReloadServers(context.Background(), newConfig)
	}()

	select {
	case <-block.started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked restart start never entered")
	}

	const concurrentCalls = 24

	var wg sync.WaitGroup
	results := make([]struct {
		status int
		body   string
		err    error
	}, concurrentCalls)

	for i := 0; i < concurrentCalls; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i].status, results[i].body, results[i].err = postCall()
		}(i)
	}

	// Give the requests time to queue on the handoff's lifecycle lock, then let
	// the reload converge onto the new connection.
	time.Sleep(200 * time.Millisecond)
	close(block.release)

	wg.Wait()

	select {
	case err := <-reloadDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("reload did not complete")
	}

	for i, result := range results {
		require.NoError(t, result.err, "concurrent call %d transport error", i)
		assert.NotEqual(t, http.StatusInternalServerError, result.status,
			"concurrent call %d got a 500 (likely use of a closed connection)", i)
		assert.Contains(t, result.body, "restart/", "call %d should route to the new connection", i)
	}

	// The old connection was closed by the handoff but never called after close.
	assert.True(t, oldC.isClosed())
	_, _, oldCallsAfterClose := oldC.stats()
	assert.Equal(t, 0, oldCallsAfterClose)

	// Every client the starter created must also report zero closed-use calls.
	for _, client := range h.starter.allClients() {
		_, _, afterClose := client.stats()
		assert.Equal(t, 0, afterClose, "client %s received %d calls after close", client.id, afterClose)
	}

	newC := h.starter.latestClient("restart")
	require.NotNil(t, newC)
	_, newCalls, newAfterClose := newC.stats()
	assert.Equal(t, concurrentCalls, newCalls, "all burst calls should land on the new connection")
	assert.Equal(t, 0, newAfterClose)
	assert.False(t, newC.isClosed())
}

// A7 baseline: without any reload, the real health check loop records OK for
// every registered server and the client set stays complete.
func TestDaemon_HealthCheckLoop_RecordsOKWithoutReload(t *testing.T) {
	t.Parallel()

	oldConfig := []runtime.Server{
		reloadTestServer("alpha", "uvx::alpha@1.0.0", "ta"),
		reloadTestServer("beta", "uvx::beta@1.0.0", "tb"),
	}
	h := newReloadHarness(t, oldConfig)
	h.seed("alpha", "alpha-client", "ta")
	h.seed("beta", "beta-client", "tb")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopDone := make(chan error, 1)
	go func() {
		loopDone <- h.d.healthCheckLoop(ctx, 5*time.Millisecond, time.Second)
	}()

	waitForCondition(t, 3*time.Second, 20*time.Millisecond, func() bool {
		return h.healthStatus("alpha") == domain.HealthStatusOK &&
			h.healthStatus("beta") == domain.HealthStatusOK
	}, "health loop did not record OK for all servers")

	assert.ElementsMatch(t, []string{"alpha", "beta"}, reloadNameStrings(h.manager.List()))

	cancel()
	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("health check loop did not stop after context cancellation")
	}
}
