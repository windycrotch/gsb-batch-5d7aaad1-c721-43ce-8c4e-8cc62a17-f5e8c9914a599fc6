package router

import (
	"encoding/json"
	"sync"
)

// productionSender adapts the existing destination handles (REST and DB-polling)
// to the DestinationSender interface used by the lifecycle worker. Destination
// handles are looked up under a read lock because UpdateRouterConfig mutates them
// when backend configuration changes.
type productionSender struct {
	mu *sync.RWMutex
	// routers maps destination id to its configured handle and enabled flag.
	routers map[int]DestinationRouterT
}

func newProductionSender() *productionSender {
	return &productionSender{
		mu:      &sync.RWMutex{},
		routers: map[int]DestinationRouterT{},
	}
}

func (s *productionSender) setRouter(destinationID int, r DestinationRouterT) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routers[destinationID] = r
}

func (s *productionSender) getRouter(destinationID int) (DestinationRouterT, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.routers[destinationID]
	return r, ok
}

// Send delivers one payload. REST destinations return per-event partial failures;
// DB-polling destinations succeed or fail for the whole payload.
func (s *productionSender) Send(jobID int64, destinationID int, payload json.RawMessage) DeliveryResult {
	r, ok := s.getRouter(destinationID)
	if !ok {
		return DeliveryResult{StatusCode: 500, ErrMsg: "destination not configured"}
	}
	if !r.Enabled {
		return DeliveryResult{StatusCode: 500, ErrMsg: "Destination Config Disabled"}
	}

	if r.RestHandle != nil {
		code, msg, failedEvents := r.RestHandle.Send(payload, map[string]interface{}{
			"JobID":          jobID,
			"destination_id": destinationID,
		})
		return DeliveryResult{StatusCode: code, ErrMsg: msg, FailedEvents: failedEvents}
	}

	if r.DBHandle != nil {
		if err := r.DBHandle.InsertPayloadInTransaction([]json.RawMessage{payload}); err != nil {
			return DeliveryResult{StatusCode: 500, ErrMsg: err.Error()}
		}
		return DeliveryResult{StatusCode: 200}
	}

	return DeliveryResult{StatusCode: 500, ErrMsg: "destination has no usable handle"}
}

// Compile-time assertion that productionSender is a DestinationSender.
var _ DestinationSender = (*productionSender)(nil)
