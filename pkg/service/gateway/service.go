package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	encryptionAPI "github.com/mycontroller-org/server/v2/pkg/encryption"
	types "github.com/mycontroller-org/server/v2/pkg/types"
	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
	serviceTY "github.com/mycontroller-org/server/v2/pkg/types/service"
	sfTY "github.com/mycontroller-org/server/v2/pkg/types/service_filter"
	"github.com/mycontroller-org/server/v2/pkg/types/topic"
	busUtils "github.com/mycontroller-org/server/v2/pkg/utils/bus_utils"
	loggerUtils "github.com/mycontroller-org/server/v2/pkg/utils/logger"
	queueUtils "github.com/mycontroller-org/server/v2/pkg/utils/queue"
	busTY "github.com/mycontroller-org/server/v2/plugin/bus/types"
	gwProvider "github.com/mycontroller-org/server/v2/plugin/gateway/provider"
	gwTY "github.com/mycontroller-org/server/v2/plugin/gateway/types"
	"go.uber.org/zap"
)

const (
	defaultQueueSize = int(50)
	defaultWorkers   = int(1)
)

type GatewayService struct {
	ctx         context.Context
	logger      *zap.Logger
	store       *Store
	bus         busTY.Plugin
	eventsQueue *queueUtils.QueueSpec
	filter      *sfTY.ServiceFilter
	enc         *encryptionAPI.Encryption
	// gatewayLocks holds a *sync.Mutex per gateway ID.
	// Start, stop and reload of the same gateway are always serialized,
	// so after a reload the store, the published state and the actual
	// running instance cannot diverge due to interleaved operations.
	gatewayLocks sync.Map
}

func New(ctx context.Context, filter *sfTY.ServiceFilter) (serviceTY.Service, error) {
	logger, err := loggerUtils.FromContext(ctx)
	if err != nil {
		return nil, err
	}
	bus, err := busTY.FromContext(ctx)
	if err != nil {
		return nil, err
	}
	enc, err := encryptionAPI.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	svc := &GatewayService{
		ctx:    ctx,
		logger: logger.Named("gateway_service"),
		store:  &Store{services: make(map[string]*gwProvider.Service)},
		bus:    bus,
		filter: filter,
		enc:    enc,
	}

	svc.eventsQueue = &queueUtils.QueueSpec{
		Topic:          topic.TopicServiceGateway,
		Queue:          queueUtils.New(svc.logger, "gateway", defaultQueueSize, svc.processEvent, defaultWorkers),
		SubscriptionId: -1,
	}

	return svc, nil
}

func (svc *GatewayService) Name() string {
	return "gateway_service"
}

// lockGateway serializes operations of a single gateway.
// Operations on different gateways can still run in parallel.
// Returns the unlock function.
func (svc *GatewayService) lockGateway(id string) func() {
	lockInterface, _ := svc.gatewayLocks.LoadOrStore(id, &sync.Mutex{})
	lock := lockInterface.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

// startGW gateway, serialized per gateway ID
func (svc *GatewayService) startGW(gatewayCfg *gwTY.Config) error {
	unlock := svc.lockGateway(gatewayCfg.ID)
	defer unlock()
	return svc.startGWUnsafe(gatewayCfg)
}

// startGWUnsafe starts a gateway. The caller must hold the per-gateway lock.
func (svc *GatewayService) startGWUnsafe(gatewayCfg *gwTY.Config) error {
	start := time.Now()

	existing := svc.store.Get(gatewayCfg.ID)
	if existing != nil && !existing.IsStopped() {
		svc.logger.Info("no action needed. gateway service is in running state.", zap.String("gatewayId", gatewayCfg.ID))
		return nil
	}
	if !gatewayCfg.Enabled { // this gateway is not enabled
		return nil
	}

	// decrypt the secrets, tokens
	err := svc.enc.DecryptSecrets(gatewayCfg)
	if err != nil {
		svc.publishState(gatewayCfg.ID, types.StatusDown, fmt.Sprintf("Failed to decrypt secrets: %s", err.Error()))
		return err
	}

	svc.logger.Info("starting a gateway", zap.Any("id", gatewayCfg.ID))

	service, err := gwProvider.GetService(svc.ctx, gatewayCfg)
	if err != nil {
		svc.logger.Error("failed to create a gateway service", zap.String("id", gatewayCfg.ID), zap.Error(err))
		svc.publishState(gatewayCfg.ID, types.StatusDown, fmt.Sprintf("Failed to create service: %s", err.Error()))
		return err
	}
	err = service.Start()
	if err != nil {
		svc.logger.Error("failed to start a gateway", zap.String("id", gatewayCfg.ID), zap.String("timeTaken", time.Since(start).String()), zap.Error(err))
		// the failed instance cleans itself up and is never added into the store,
		// so no half-started instance is left behind
		svc.publishState(gatewayCfg.ID, types.StatusDown, fmt.Sprintf("Failed to start: %s", err.Error()))
		return fmt.Errorf("failed to start the gateway [%s]: %w", gatewayCfg.ID, err)
	}

	svc.logger.Info("started a gateway", zap.String("id", gatewayCfg.ID), zap.String("timeTaken", time.Since(start).String()))
	svc.store.Add(service)
	if existing != nil {
		// a stopped instance was kept in the store only to retain its sleeping
		// queue. It is now replaced: carry the pending messages over, so they
		// are not lost on the transition.
		service.ImportSleepingQueue(existing.GetGatewaySleepingQueue())
	}
	svc.publishState(gatewayCfg.ID, types.StatusUp, "Started successfully")
	return nil
}

// stopGW gateway, serialized per gateway ID
func (svc *GatewayService) stopGW(id string) error {
	unlock := svc.lockGateway(id)
	defer unlock()
	return svc.stopGWUnsafe(id, true)
}

// stopGWUnsafe stops a gateway. The caller must hold the per-gateway lock.
// On success the instance is removed from the store when removeOnSuccess is set.
// On failure the instance is kept in the store and an error is returned,
// so a later stop/reload can retry.
func (svc *GatewayService) stopGWUnsafe(id string, removeOnSuccess bool) error {
	start := time.Now()
	svc.logger.Info("stopping a gateway", zap.Any("id", id))
	service := svc.store.Get(id)
	if service == nil {
		return nil
	}
	err := service.Stop()
	if err != nil {
		svc.logger.Error("failed to stop a gateway", zap.String("id", id), zap.String("timeTaken", time.Since(start).String()), zap.Error(err))
		svc.publishState(id, types.StatusDown, fmt.Sprintf("Failed to stop: %s", err.Error()))
		return fmt.Errorf("failed to stop the gateway [%s]: %w", id, err)
	}
	svc.logger.Info("stopped a gateway", zap.String("id", id), zap.String("timeTaken", time.Since(start).String()))
	svc.publishState(id, types.StatusDown, "Stopped by request")
	if removeOnSuccess {
		svc.store.Remove(id)
	}
	return nil
}

// reloadGW reloads a gateway: stops the current instance and starts a new one
// with the received config. The whole operation is serialized per gateway ID.
//
//   - if the stop fails, the reload is aborted and an error is returned. The
//     previous instance stays in the store, so a later reload/stop can retry.
//   - if the start fails, no half-started instance is left behind and the
//     previous (stopped) instance is kept in the store, so its sleeping queue
//     remains queryable and clearable until a reload actually replaces it.
//   - on success the replacement instance takes over the pending sleeping
//     queue messages of the previous instance.
func (svc *GatewayService) reloadGW(gatewayCfg *gwTY.Config) error {
	unlock := svc.lockGateway(gatewayCfg.ID)
	defer unlock()

	if svc.store.Get(gatewayCfg.ID) != nil {
		// stop the previous instance, but keep it in the store:
		// it gets replaced only when the new instance starts successfully
		if err := svc.stopGWUnsafe(gatewayCfg.ID, false); err != nil {
			return err
		}
	}
	return svc.startGWUnsafe(gatewayCfg)
}

// unloadAll stops all the gateways.
// A failure on a single gateway neither blocks the others nor leaves
// the instance behind in the store.
func (svc *GatewayService) unloadAll() {
	ids := svc.store.ListIDs()
	for _, id := range ids {
		err := svc.stopGW(id)
		if err != nil {
			svc.logger.Error("error on stopping a gateway", zap.String("id", id), zap.Error(err))
			// the service is going down, do not leave the instance behind in the store
			svc.store.Remove(id)
		}
	}
}

// publishState sends the gateway state to the resource service
func (svc *GatewayService) publishState(id, status, message string) {
	state := types.State{
		Status:  status,
		Since:   time.Now(),
		Message: message,
	}
	busUtils.SetGatewayState(svc.logger, svc.bus, id, state)
}

// returns sleeping queue messages from the given gateway ID
func (svc *GatewayService) getGatewaySleepingQueue(gatewayID string) *map[string][]msgTY.Message {
	service := svc.store.Get(gatewayID)
	if service != nil {
		messages := service.GetGatewaySleepingQueue()
		return &messages
	}
	return nil
}

// returns sleeping queue messages from the given gateway ID and node ID
func (svc *GatewayService) getNodeSleepingQueue(gatewayID, nodeID string) *[]msgTY.Message {
	service := svc.store.Get(gatewayID)
	if service != nil {
		messages := service.GetNodeSleepingQueue(nodeID)
		return &messages
	}
	return nil
}

// clears sleeping queue of a gateway
func (svc *GatewayService) clearGatewaySleepingQueue(gatewayID string) {
	service := svc.store.Get(gatewayID)
	if service != nil {
		service.ClearGatewaySleepingQueue()
	}
}

// clears sleeping queue of a node
func (svc *GatewayService) clearNodeSleepingQueue(gatewayID, nodeID string) {
	service := svc.store.Get(gatewayID)
	if service != nil {
		service.ClearNodeSleepingQueue(nodeID)
	}
}
