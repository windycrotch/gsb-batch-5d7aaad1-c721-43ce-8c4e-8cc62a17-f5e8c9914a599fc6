package router

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"kassette.ai/kassette-server/backendconfig"
	"kassette.ai/kassette-server/integrations"
	"kassette.ai/kassette-server/integrations/anaplan"
	"kassette.ai/kassette-server/integrations/postgres"
	"kassette.ai/kassette-server/integrations/powerbi"
	jobsdb "kassette.ai/kassette-server/jobs"
	stats "kassette.ai/kassette-server/services"
	"kassette.ai/kassette-server/utils"
	"kassette.ai/kassette-server/utils/logger"
)

var (
	DB_BATCH_FETCH_SIZE    int
	MAX_PROCESS_WORKER     int
	MAX_BATCH_PAYLOAD_SIZE int
	// RouterPollInterval controls how long an idle worker waits before re-claiming.
	RouterPollInterval time.Duration

	// activeSender is the registry that backs every router HandleT's delivery
	// path. UpdateRouterConfig populates it as backend config changes arrive.
	activeSender         *productionSender
	destinationDetailMap map[int]backendconfig.DestinationDetailT
	destinationMutexMap  map[int]*sync.RWMutex
)

func init() {
	DB_BATCH_FETCH_SIZE = 100
	MAX_PROCESS_WORKER = 10
	MAX_BATCH_PAYLOAD_SIZE = 10
	RouterPollInterval = 2 * time.Second
	activeSender = newProductionSender()
	destinationDetailMap = map[int]backendconfig.DestinationDetailT{}
	destinationMutexMap = map[int]*sync.RWMutex{}
}

type DBHandleI interface {
	Connect(string) bool
	InsertPayloadInTransaction([]json.RawMessage) error
}

type RestHandleI interface {
	Init(string) bool
	Send(json.RawMessage, map[string]interface{}) (int, string, []interface{})
}

type DestinationRouterT struct {
	DBHandle   DBHandleI   `json:"DBHandle"`
	RestHandle RestHandleI `json:"RestHandle"`
	Enabled    bool        `json:"Enabled"`
}

// JobProcessRequestT / JobProcessResponseT are retained for compatibility with
// integrations and any external callers that construct router requests.
type JobProcessRequestT struct {
	JobID         int64           `json:"JobID"`
	AttemptNum    int             `json:"AttemptNum"`
	DestinationID int             `json:"DestinationID"`
	EventPayload  json.RawMessage `json:"EventPayload"`
}

type JobProcessResponseT struct {
	JobID         int64           `json:"JobID"`
	AttemptNum    int             `json:"AttemptNum"`
	State         string          `json:"State"`
	ErrorCode     string          `json:"ErrorCode"`
	ErrorResponse json.RawMessage `json:"ErrorResponse"`
}

// HandleT is the router module handle. It owns the lifecycle worker pool and its
// cancellation so that graceful shutdown can drain in-flight jobs.
type HandleT struct {
	JobsDB   *jobsdb.HandleT
	ConfigDB *backendconfig.HandleT

	sender    *productionSender
	lifecycle *Lifecycle

	cancel context.CancelFunc
	stopWg sync.WaitGroup

	destFailure  *stats.KassetteStats
	destSuccess  *stats.KassetteStats
	destDisabled *stats.KassetteStats
}

// CreateNewJobWithFailedEvents re-queues events that a destination individually
// rejected as a brand new job, leaving the original job to be marked succeeded.
func (router *HandleT) CreateNewJobWithFailedEvents(events []interface{}, destinationID int) {
	batchPayload := integrations.BatchPayloadT{}
	batchPayload.Payload = events
	batchPayloadArr := []interface{}{batchPayload}
	destBatchPayload, _ := json.Marshal(batchPayloadArr)
	newJob := jobsdb.JobT{
		UUID:         uuid.New(),
		Parameters:   []byte(fmt.Sprintf(`{"destination_id": "%d"}`, destinationID)),
		CreatedAt:    time.Now(),
		ExpireAt:     time.Now(),
		CustomVal:    "",
		EventPayload: destBatchPayload,
	}
	router.JobsDB.Store([]*jobsdb.JobT{&newJob})
	logger.Info(fmt.Sprintf("Storing failed events as new job for destination %d", destinationID))
}

func UpdateRouterConfig(connection backendconfig.ConnectionDetailT) {
	destinationID := connection.DestinationDetail.Destination.ID
	newDetail := connection.DestinationDetail
	destCatalogue := newDetail.Catalogue
	oldDetail, exist := destinationDetailMap[destinationID]
	if destCatalogue.Access == backendconfig.DestAccessType["DBPOLLING"] {
		if !exist || newDetail.Destination.Config != oldDetail.Destination.Config {
			if _, ok := destinationMutexMap[destinationID]; !ok {
				destinationMutexMap[destinationID] = &sync.RWMutex{}
			}
			destinationMutexMap[destinationID].Lock()
			var dbHandle DBHandleI
			if destCatalogue.Name == "Postgres" {
				dbHandle = &postgres.HandleT{}
			}
			status := dbHandle.Connect(newDetail.Destination.Config)
			// Publish the handle into the shared sender so the lifecycle workers
			// deliver through the latest destination configuration.
			activeSender.setRouter(destinationID, DestinationRouterT{
				DBHandle: dbHandle,
				Enabled:  status,
			})
			destinationMutexMap[destinationID].Unlock()
		}
	} else if destCatalogue.Access == backendconfig.DestAccessType["REST"] {
		if !exist || newDetail.Destination.Config != oldDetail.Destination.Config {
			if _, ok := destinationMutexMap[destinationID]; !ok {
				destinationMutexMap[destinationID] = &sync.RWMutex{}
			}
			destinationMutexMap[destinationID].Lock()
			var restHandle RestHandleI
			if destCatalogue.Name == "PowerBI" {
				restHandle = &powerbi.HandleT{}
			} else if destCatalogue.Name == "Anaplan" {
				restHandle = &anaplan.HandleT{}
			}
			status := restHandle.Init(newDetail.Destination.Config)
			activeSender.setRouter(destinationID, DestinationRouterT{
				RestHandle: restHandle,
				Enabled:    status,
			})
			destinationMutexMap[destinationID].Unlock()
		}
	}
	if _, ok := destinationMutexMap[destinationID]; !ok {
		destinationMutexMap[destinationID] = &sync.RWMutex{}
	}
	destinationMutexMap[destinationID].Lock()
	destinationDetailMap[destinationID] = newDetail
	destinationMutexMap[destinationID].Unlock()
}

func BackendConfigSubscriber() {
	ch := make(chan utils.DataEvent)
	backendconfig.Subscribe(ch)
	for {
		config := <-ch
		detail := config.Data.(backendconfig.ConnectionDetailsT)
		for _, conn := range detail.Connections {
			go UpdateRouterConfig(conn)
		}
	}
}

// Setup wires the router lifecycle on top of the jobs DB. The worker pool claims
// jobs atomically, delivers them through the production sender (which tracks
// destination handles from backend config), and records outcomes through the
// jobsdb state machine.
func (router *HandleT) Setup(jobsDB *jobsdb.HandleT, configDB *backendconfig.HandleT) {
	router.JobsDB = jobsDB
	router.ConfigDB = configDB

	router.destFailure = stats.NewStat("dest.failure")
	router.destSuccess = stats.NewStat("dest.success")
	router.destDisabled = stats.NewStat("dest.disabled")

	// Use the package-level registry that UpdateRouterConfig keeps in sync with
	// backend configuration.
	router.sender = activeSender

	ctx, cancel := context.WithCancel(context.Background())
	router.cancel = cancel

	router.lifecycle = NewLifecycle(jobsDB, router.sender, MAX_PROCESS_WORKER,
		DB_BATCH_FETCH_SIZE, RouterPollInterval)
	router.lifecycle.SetResultCallback(router.recordDelivery)

	logger.Info("Router Started!")
	go BackendConfigSubscriber()
	router.lifecycle.Start(ctx)
}

// recordDelivery updates destination-level delivery metrics. A disabled or
// non-2xx destination counts as a failure; an accepted delivery counts as success.
func (router *HandleT) recordDelivery(destinationID int, res DeliveryResult) {
	switch {
	case res.StatusCode == 200 || res.StatusCode == 202:
		router.destSuccess.Increment(strconv.Itoa(destinationID), 1)
	case res.StatusCode == 500 && res.ErrMsg == "Destination Config Disabled":
		router.destDisabled.Increment(strconv.Itoa(destinationID), 1)
	default:
		router.destFailure.Increment(strconv.Itoa(destinationID), 1)
	}
}

// Shutdown gracefully stops the worker pool and waits for in-flight workers to
// finish their current iteration. Jobs still marked executing at shutdown are
// reclaimed to a retryable state on the next process startup.
func (router *HandleT) Shutdown() {
	if router.cancel != nil {
		router.cancel()
	}
	if router.lifecycle != nil {
		router.lifecycle.Stop()
	}
}
