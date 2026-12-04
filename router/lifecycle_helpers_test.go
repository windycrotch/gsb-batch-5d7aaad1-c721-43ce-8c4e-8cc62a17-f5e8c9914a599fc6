package router

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	jobsdb "kassette.ai/kassette-server/jobs"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// fakeSender is a deterministic DestinationSender used to drive the router
// lifecycle without a real destination. It records every delivery (so duplicate
// delivery is detectable), can fail a configurable number of times per job, and can
// return partial failures.
type fakeSender struct {
	mu sync.Mutex

	// failNTimes maps job id to the number of consecutive failures before success.
	failNTimes map[int64]int
	// partialFailures maps job id to events that should be reported as individually
	// rejected on the first successful delivery.
	partialFailures map[int64][]interface{}
	// alwaysFail makes every delivery fail regardless of the per-job counters.
	alwaysFail bool

	deliveries   map[int64]int
	deliveredIDs []int64
	// block, when non-nil, makes Send wait until it is closed - used to hold a job in
	// flight while testing graceful shutdown.
	block chan struct{}
}

func newFakeSender() *fakeSender {
	return &fakeSender{
		failNTimes:      map[int64]int{},
		partialFailures: map[int64][]interface{}{},
		deliveries:      map[int64]int{},
	}
}

func (f *fakeSender) Send(jobID int64, destinationID int, payload json.RawMessage) DeliveryResult {
	if f.block != nil {
		<-f.block
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.deliveries[jobID]++
	f.deliveredIDs = append(f.deliveredIDs, jobID)

	if f.alwaysFail {
		return DeliveryResult{StatusCode: 500, ErrMsg: "forced failure"}
	}
	if remaining := f.failNTimes[jobID]; remaining > 0 {
		f.failNTimes[jobID] = remaining - 1
		return DeliveryResult{StatusCode: 500, ErrMsg: "transient failure"}
	}
	if failed, ok := f.partialFailures[jobID]; ok && len(failed) > 0 {
		events := failed
		delete(f.partialFailures, jobID)
		return DeliveryResult{StatusCode: 200, FailedEvents: events}
	}
	return DeliveryResult{StatusCode: 200}
}

func (f *fakeSender) deliveryCount(jobID int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deliveries[jobID]
}

func (f *fakeSender) totalDeliveries() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deliveredIDs)
}

// newTestLifecycle builds a router Lifecycle backed by real Postgres with a unique
// table prefix and a short backoff so retry tests run quickly.
func newTestLifecycle(t *testing.T, prefix string, sender DestinationSender, workers int) (*Lifecycle, *jobsdb.HandleT) {
	t.Helper()
	handle := &jobsdb.HandleT{}
	handle.Setup(false, prefix, 0, false, false)
	require.NotNil(t, handle.DB())
	handle.SetRetryConfigForTest(3, 40*time.Millisecond, 5*time.Second)

	lc := NewLifecycle(handle, sender, workers, 20, 25*time.Millisecond)

	t.Cleanup(func() {
		for _, ds := range handle.GetDatasetsForTest() {
			_, _ = handle.DB().Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", ds.JobStatusTable))
			_, _ = handle.DB().Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", ds.JobTable))
		}
		_ = handle.DB().Close()
	})
	return lc, handle
}

// seedRouterJob inserts a job targeting the given destination and returns its id.
func seedRouterJob(t *testing.T, handle *jobsdb.HandleT, destinationID int) int64 {
	t.Helper()
	ds := handle.GetDatasetsForTest()
	require.NotEmpty(t, ds)
	var id int64
	err := handle.DB().QueryRow(fmt.Sprintf(`
		INSERT INTO %s (uuid, parameters, custom_val, event_payload, created_at, expire_at)
		VALUES ($1, $2::jsonb, '', $3::jsonb, now(), now()) RETURNING job_id`,
		ds[len(ds)-1].JobTable),
		uuid.NewString(),
		fmt.Sprintf(`{"destination_id":"%d"}`, destinationID),
		`{"batch":[{"id":"e1"}]}`).Scan(&id)
	require.NoError(t, err)
	return id
}

// waitFor polls until cond returns true or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	require.True(t, cond(), "condition not met within %s", timeout)
}
