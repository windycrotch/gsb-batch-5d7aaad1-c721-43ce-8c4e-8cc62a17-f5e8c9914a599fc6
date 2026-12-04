package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	encryptionAPI "github.com/mycontroller-org/server/v2/pkg/encryption"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	"github.com/mycontroller-org/server/v2/pkg/types/cmap"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	rsTY "github.com/mycontroller-org/server/v2/pkg/types/resource_service"
	sfTY "github.com/mycontroller-org/server/v2/pkg/types/service_filter"
	"github.com/mycontroller-org/server/v2/pkg/types/topic"
	loggerUtils "github.com/mycontroller-org/server/v2/pkg/utils/logger"
	busTY "github.com/mycontroller-org/server/v2/plugin/bus/types"
	gwPlugin "github.com/mycontroller-org/server/v2/plugin/gateway"
	providerTY "github.com/mycontroller-org/server/v2/plugin/gateway/provider/type"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// mock provider plugin, used as a local stand-in for real providers.
// It needs no serial port or network device and its start/close behavior
// can be controlled per gateway ID.

const mockProviderName = "test_mock"

// mockBehavior controls how the mock provider instances of a gateway behave.
// It is shared by all the instances created for a gateway ID, so a test can
// change the behavior between two reloads.
type mockBehavior struct {
	mutex    sync.Mutex
	startErr error
	closeErr error
}

func (b *mockBehavior) set(startErr, closeErr error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.startErr = startErr
	b.closeErr = closeErr
}

func (b *mockBehavior) get() (startErr, closeErr error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.startErr, b.closeErr
}

// mockProvider is a local provider stand-in
type mockProvider struct {
	gatewayID  string
	behavior   *mockBehavior
	startCalls int32
	closeCalls int32
	mutex      sync.Mutex
}

func (p *mockProvider) Name() string { return mockProviderName }

func (p *mockProvider) Start(rawMessageReceiveFunc func(rawMsg *msgTY.RawMessage) error) error {
	startErr, _ := p.behavior.get()
	mockHubInstance.enter(p.gatewayID)
	time.Sleep(2 * time.Millisecond) // widen the window to detect missing serialization
	mockHubInstance.exit(p.gatewayID)
	p.mutex.Lock()
	p.startCalls++
	p.mutex.Unlock()
	return startErr
}

func (p *mockProvider) Close() error {
	_, closeErr := p.behavior.get()
	mockHubInstance.enter(p.gatewayID)
	time.Sleep(2 * time.Millisecond) // widen the window to detect missing serialization
	mockHubInstance.exit(p.gatewayID)
	p.mutex.Lock()
	p.closeCalls++
	p.mutex.Unlock()
	return closeErr
}

func (p *mockProvider) Post(message *msgTY.Message) error { return nil }

func (p *mockProvider) ConvertToMessages(rawMessage *msgTY.RawMessage) ([]*msgTY.Message, error) {
	return nil, nil
}

func (p *mockProvider) getStartCalls() int32 {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.startCalls
}

func (p *mockProvider) getCloseCalls() int32 {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.closeCalls
}

// mockHub keeps track of the created mock providers and of the number of
// provider start/close executions currently in flight per gateway ID.
// If start/stop/reload of a gateway are serialized, the in-flight count
// of a gateway never exceeds 1.
type mockHub struct {
	mutex       sync.Mutex
	behaviors   map[string]*mockBehavior
	providers   map[string][]*mockProvider
	inflight    map[string]int
	maxInflight map[string]int
}

var mockHubInstance = &mockHub{
	behaviors:   make(map[string]*mockBehavior),
	providers:   make(map[string][]*mockProvider),
	inflight:    make(map[string]int),
	maxInflight: make(map[string]int),
}

func (h *mockHub) reset(gatewayID string) *mockBehavior {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	behavior := &mockBehavior{}
	h.behaviors[gatewayID] = behavior
	h.providers[gatewayID] = nil
	h.inflight[gatewayID] = 0
	h.maxInflight[gatewayID] = 0
	return behavior
}

func (h *mockHub) behavior(gatewayID string) *mockBehavior {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	if behavior, found := h.behaviors[gatewayID]; found {
		return behavior
	}
	behavior := &mockBehavior{}
	h.behaviors[gatewayID] = behavior
	return behavior
}

func (h *mockHub) addProvider(gatewayID string, provider *mockProvider) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.providers[gatewayID] = append(h.providers[gatewayID], provider)
}

func (h *mockHub) getProviders(gatewayID string) []*mockProvider {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	providers := make([]*mockProvider, len(h.providers[gatewayID]))
	copy(providers, h.providers[gatewayID])
	return providers
}

func (h *mockHub) enter(gatewayID string) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.inflight[gatewayID]++
	if h.inflight[gatewayID] > h.maxInflight[gatewayID] {
		h.maxInflight[gatewayID] = h.inflight[gatewayID]
	}
}

func (h *mockHub) exit(gatewayID string) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	h.inflight[gatewayID]--
}

func (h *mockHub) getMaxInflight(gatewayID string) int {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	return h.maxInflight[gatewayID]
}

func init() {
	gwPlugin.Register(mockProviderName, func(ctx context.Context, config *gwTY.Config) (providerTY.Plugin, error) {
		provider := &mockProvider{
			gatewayID: config.ID,
			behavior:  mockHubInstance.behavior(config.ID),
		}
		mockHubInstance.addProvider(config.ID, provider)
		return provider, nil
	})
}

// fakeBus is an in-memory bus implementation for tests.
// It records the gateway states published via SetGatewayState.
type fakeBus struct {
	mutex         sync.Mutex
	subscriptions map[int64]busTY.CallBackFunc
	topics        map[string][]int64
	nextID        int64
	states        map[string]types.State
}

func newFakeBus() *fakeBus {
	return &fakeBus{
		subscriptions: make(map[int64]busTY.CallBackFunc),
		topics:        make(map[string][]int64),
		nextID:        0,
		states:        make(map[string]types.State),
	}
}

func (b *fakeBus) Name() string { return "fake_bus" }

func (b *fakeBus) Close() error { return nil }

func (b *fakeBus) Publish(topicName string, data interface{}) error {
	if topicName == topic.TopicServiceResourceServer {
		if event, ok := data.(*rsTY.ServiceEvent); ok && event.Type == rsTY.TypeGateway && event.Command == rsTY.CommandUpdateState {
			state := &types.State{}
			if err := event.LoadData(state); err == nil {
				b.mutex.Lock()
				b.states[event.ID] = *state
				b.mutex.Unlock()
			}
		}
	}
	b.mutex.Lock()
	ids := make([]int64, 0)
	for _, id := range b.topics[topicName] {
		ids = append(ids, id)
	}
	handlers := make([]busTY.CallBackFunc, 0)
	for _, id := range ids {
		if handler, found := b.subscriptions[id]; found {
			handlers = append(handlers, handler)
		}
	}
	b.mutex.Unlock()

	busData := &busTY.BusData{Topic: topicName}
	if err := busData.SetData(data); err != nil {
		return err
	}
	for _, handler := range handlers {
		handler(busData)
	}
	return nil
}

func (b *fakeBus) Subscribe(topicName string, handler busTY.CallBackFunc) (int64, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	b.nextID++
	b.subscriptions[b.nextID] = handler
	b.topics[topicName] = append(b.topics[topicName], b.nextID)
	return b.nextID, nil
}

func (b *fakeBus) Unsubscribe(topicName string, subscriptionID int64) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	delete(b.subscriptions, subscriptionID)
	ids := b.topics[topicName]
	for index, id := range ids {
		if id == subscriptionID {
			b.topics[topicName] = append(ids[:index], ids[index+1:]...)
			break
		}
	}
	return nil
}

func (b *fakeBus) QueueSubscribe(topicName, queueName string, handler busTY.CallBackFunc) (int64, error) {
	return b.Subscribe(topicName, handler)
}

func (b *fakeBus) QueueUnsubscribe(topicName, queueName string, subscriptionID int64) error {
	return b.Unsubscribe(topicName, subscriptionID)
}

func (b *fakeBus) UnsubscribeAll(topicName string) error { return nil }

func (b *fakeBus) PausePublish() {}

func (b *fakeBus) ResumePublish() {}

func (b *fakeBus) TopicPrefix() string { return "" }

func (b *fakeBus) getState(gatewayID string) (types.State, bool) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	state, found := b.states[gatewayID]
	return state, found
}

// helpers

func newTestGatewayService(t *testing.T) (*GatewayService, *fakeBus) {
	t.Helper()
	logger := zap.NewNop()
	bus := newFakeBus()
	ctx := context.Background()
	ctx = loggerUtils.WithContext(ctx, logger)
	ctx = busTY.WithContext(ctx, bus)
	ctx = encryptionAPI.WithContext(ctx, encryptionAPI.New(logger, "test-secret", nil, "ENC>>"))

	svcInterface, err := New(ctx, &sfTY.ServiceFilter{})
	require.NoError(t, err)
	svc, ok := svcInterface.(*GatewayService)
	require.True(t, ok)
	t.Cleanup(func() {
		svc.unloadAll()
		svc.eventsQueue.Close()
	})
	return svc, bus
}

func testGatewayConfig(id string) *gwTY.Config {
	return &gwTY.Config{
		ID:       id,
		Enabled:  true,
		Provider: cmap.CustomMap{types.KeyType: mockProviderName},
		Labels:   cmap.CustomStringMap{},
	}
}

func sleepingQueueMessages(gatewayID string) map[string][]msgTY.Message {
	return map[string][]msgTY.Message{
		"node-1": {
			{
				GatewayID: gatewayID,
				NodeID:    "node-1",
				SourceID:  "sensor-1",
				Type:      msgTY.TypeSet,
				Payloads:  []msgTY.Payload{{Key: "k1", Value: "v1"}},
				Timestamp: time.Now(),
			},
		},
		"node-2": {
			{
				GatewayID: gatewayID,
				NodeID:    "node-2",
				SourceID:  "sensor-2",
				Type:      msgTY.TypeSet,
				Payloads:  []msgTY.Payload{{Key: "k2", Value: "v2"}},
				Timestamp: time.Now(),
			},
		},
	}
}

func startTestGateway(t *testing.T, svc *GatewayService, gatewayID string) {
	t.Helper()
	require.NoError(t, svc.startGW(testGatewayConfig(gatewayID)))
	require.NotNil(t, svc.store.Get(gatewayID))
}

// tests

// reload replaces the running instance, releases the old one and carries the
// sleeping queue messages over to the new instance
func TestReloadSuccess(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-reload-success"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)
	oldService := svc.store.Get(gatewayID)
	oldService.ImportSleepingQueue(sleepingQueueMessages(gatewayID))

	newCfg := testGatewayConfig(gatewayID)
	newCfg.Description = "updated config"
	require.NoError(t, svc.reloadGW(newCfg))

	// store holds the replacement instance
	newService := svc.store.Get(gatewayID)
	require.NotNil(t, newService)
	assert.NotSame(t, oldService, newService)
	assert.False(t, newService.IsStopped())

	// old provider instance was closed, the new one was started
	providers := mockHubInstance.getProviders(gatewayID)
	require.Len(t, providers, 2)
	assert.Equal(t, int32(1), providers[0].getCloseCalls())
	assert.Equal(t, int32(1), providers[1].getStartCalls())

	// published state matches the running instance
	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusUp, state.Status)

	// sleeping queue messages survived the reload
	queue := svc.getGatewaySleepingQueue(gatewayID)
	require.NotNil(t, queue)
	assert.Len(t, *queue, 2)
	assert.Len(t, (*queue)["node-1"], 1)
	assert.Len(t, (*queue)["node-2"], 1)
}

// when the stop fails, the reload aborts with an observable error, the old
// instance stays in the store and a later reload retries the stop
func TestReloadStopFailureThenRetry(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-reload-stop-failure"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)
	oldService := svc.store.Get(gatewayID)
	oldService.ImportSleepingQueue(sleepingQueueMessages(gatewayID))

	// stop fails: reload must abort with an error and keep the old instance
	behavior.set(nil, errors.New("close failed"))
	err := svc.reloadGW(testGatewayConfig(gatewayID))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to stop")
	assert.Same(t, oldService, svc.store.Get(gatewayID))

	// the failure is visible on the published state
	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusDown, state.Status)
	assert.Contains(t, state.Message, "Failed to stop")

	// no replacement instance was created
	assert.Len(t, mockHubInstance.getProviders(gatewayID), 1)

	// retry with a healthy provider: the stop is retried and the reload succeeds
	behavior.set(nil, nil)
	require.NoError(t, svc.reloadGW(testGatewayConfig(gatewayID)))

	newService := svc.store.Get(gatewayID)
	require.NotNil(t, newService)
	assert.NotSame(t, oldService, newService)

	providers := mockHubInstance.getProviders(gatewayID)
	require.Len(t, providers, 2)
	assert.Equal(t, int32(2), providers[0].getCloseCalls()) // stop retried on the old instance
	assert.Equal(t, int32(1), providers[1].getStartCalls())

	state, found = bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusUp, state.Status)

	// sleeping queue messages survived
	queue := svc.getGatewaySleepingQueue(gatewayID)
	require.NotNil(t, queue)
	assert.Len(t, *queue, 2)
}

// when the start fails, no half-started instance is left behind and the
// previous instance is kept, so its sleeping queue stays queryable and
// clearable until a reload actually replaces it
func TestReloadStartFailureRollback(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-reload-start-failure"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)
	oldService := svc.store.Get(gatewayID)
	oldService.ImportSleepingQueue(sleepingQueueMessages(gatewayID))

	// start fails: reload returns an error
	behavior.set(errors.New("start failed"), nil)
	err := svc.reloadGW(testGatewayConfig(gatewayID))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start")

	// the previous instance is kept in the store (stopped), the failed
	// half-started instance is not left behind
	current := svc.store.Get(gatewayID)
	require.NotNil(t, current)
	assert.Same(t, oldService, current)
	assert.True(t, current.IsStopped())
	assert.Len(t, svc.store.ListIDs(), 1)

	// the failed instance was created but is not referenced anywhere
	providers := mockHubInstance.getProviders(gatewayID)
	require.Len(t, providers, 2)
	assert.Equal(t, int32(1), providers[1].getStartCalls())

	// published state reflects that nothing is running
	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusDown, state.Status)
	assert.Contains(t, state.Message, "Failed to start")

	// the sleeping queue is still queryable
	queue := svc.getGatewaySleepingQueue(gatewayID)
	require.NotNil(t, queue)
	assert.Len(t, *queue, 2)

	// and clearable
	svc.clearGatewaySleepingQueue(gatewayID)
	queue = svc.getGatewaySleepingQueue(gatewayID)
	require.NotNil(t, queue)
	assert.Len(t, *queue, 0)

	// retry with a healthy provider: the stopped placeholder is replaced
	oldService.ImportSleepingQueue(sleepingQueueMessages(gatewayID))
	behavior.set(nil, nil)
	require.NoError(t, svc.reloadGW(testGatewayConfig(gatewayID)))

	newService := svc.store.Get(gatewayID)
	require.NotNil(t, newService)
	assert.NotSame(t, oldService, newService)
	assert.False(t, newService.IsStopped())

	state, found = bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusUp, state.Status)

	queue = svc.getGatewaySleepingQueue(gatewayID)
	require.NotNil(t, queue)
	assert.Len(t, *queue, 2)
}

// a failed start without a previous instance leaves the store empty
func TestStartFailureLeavesNoInstance(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-start-failure"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(errors.New("start failed"), nil)

	err := svc.startGW(testGatewayConfig(gatewayID))
	require.Error(t, err)
	assert.Nil(t, svc.store.Get(gatewayID))
	assert.Empty(t, svc.store.ListIDs())

	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusDown, state.Status)
}

// a failed stop keeps the instance in the store and returns an error,
// a retry stops it
func TestStopFailureKeepsInstanceRetryable(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-stop-failure"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)

	behavior.set(nil, errors.New("close failed"))
	err := svc.stopGW(gatewayID)
	require.Error(t, err)
	assert.NotNil(t, svc.store.Get(gatewayID))

	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusDown, state.Status)
	assert.Contains(t, state.Message, "Failed to stop")

	behavior.set(nil, nil)
	require.NoError(t, svc.stopGW(gatewayID))
	assert.Nil(t, svc.store.Get(gatewayID))
}

// concurrent reloads of the same gateway are serialized: the provider
// start/close of a gateway never overlap and the final store, state and
// running instance are consistent
func TestConcurrentReload(t *testing.T) {
	svc, bus := newTestGatewayService(t)
	gatewayID := "gw-concurrent-reload"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)

	const workers = 8
	const reloadsPerWorker = 4
	var wg sync.WaitGroup
	errs := make([]error, workers*reloadsPerWorker)
	index := int32(0)
	var indexMutex sync.Mutex
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < reloadsPerWorker; i++ {
				err := svc.reloadGW(testGatewayConfig(gatewayID))
				indexMutex.Lock()
				errs[index] = err
				index++
				indexMutex.Unlock()
			}
		}()
	}
	wg.Wait()

	for _, err := range errs {
		assert.NoError(t, err)
	}

	// start/close executions of this gateway never overlapped
	assert.Equal(t, 1, mockHubInstance.getMaxInflight(gatewayID))

	// store, state and running instance are consistent
	service := svc.store.Get(gatewayID)
	require.NotNil(t, service)
	assert.False(t, service.IsStopped())
	assert.Len(t, svc.store.ListIDs(), 1)

	state, found := bus.getState(gatewayID)
	require.True(t, found)
	assert.Equal(t, types.StatusUp, state.Status)

	// every created instance except the last one was closed exactly once
	providers := mockHubInstance.getProviders(gatewayID)
	require.Len(t, providers, 1+workers*reloadsPerWorker)
	for i, provider := range providers[:len(providers)-1] {
		assert.Equal(t, int32(1), provider.getCloseCalls(), fmt.Sprintf("provider %d should be closed once", i))
	}
	assert.Equal(t, int32(0), providers[len(providers)-1].getCloseCalls())
}

// mixed concurrent operations on the same gateway are serialized and leave a
// consistent state
func TestConcurrentMixedOperations(t *testing.T) {
	svc, _ := newTestGatewayService(t)
	gatewayID := "gw-concurrent-mixed"
	behavior := mockHubInstance.reset(gatewayID)
	behavior.set(nil, nil)

	startTestGateway(t, svc, gatewayID)

	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				switch worker % 3 {
				case 0:
					_ = svc.reloadGW(testGatewayConfig(gatewayID))
				case 1:
					_ = svc.stopGW(gatewayID)
				case 2:
					_ = svc.startGW(testGatewayConfig(gatewayID))
				}
			}
		}(w)
	}
	wg.Wait()

	// start/close executions of this gateway never overlapped
	assert.Equal(t, 1, mockHubInstance.getMaxInflight(gatewayID))

	// whatever the final shape is, store and instance agree:
	// either no instance, or exactly one instance that is not stopped
	ids := svc.store.ListIDs()
	if len(ids) == 0 {
		return
	}
	require.Len(t, ids, 1)
	service := svc.store.Get(gatewayID)
	require.NotNil(t, service)
	assert.False(t, service.IsStopped())
}

// on shutdown a single failing gateway does not block the others and no
// stopped instance is left behind in the store
func TestUnloadAllWithPartialFailure(t *testing.T) {
	svc, _ := newTestGatewayService(t)
	okID := "gw-unload-ok"
	failingID := "gw-unload-failing"
	okBehavior := mockHubInstance.reset(okID)
	okBehavior.set(nil, nil)
	failingBehavior := mockHubInstance.reset(failingID)
	failingBehavior.set(nil, nil)

	startTestGateway(t, svc, okID)
	startTestGateway(t, svc, failingID)
	require.Len(t, svc.store.ListIDs(), 2)

	// one gateway fails to stop
	failingBehavior.set(nil, errors.New("close failed"))
	svc.unloadAll()

	// both gateways were attempted and neither is left behind in the store
	assert.Empty(t, svc.store.ListIDs())
	okProviders := mockHubInstance.getProviders(okID)
	require.Len(t, okProviders, 1)
	assert.Equal(t, int32(1), okProviders[0].getCloseCalls())
	failingProviders := mockHubInstance.getProviders(failingID)
	require.Len(t, failingProviders, 1)
	assert.Equal(t, int32(1), failingProviders[0].getCloseCalls())
}
