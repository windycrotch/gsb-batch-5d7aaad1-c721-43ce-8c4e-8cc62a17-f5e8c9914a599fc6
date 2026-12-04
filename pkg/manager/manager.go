// Package manager provides definition of manager
package manager

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/sirupsen/logrus"

	"github.com/sjtug/lug/pkg/config"
	"github.com/sjtug/lug/pkg/worker"
)

const (
	// SigStart is a signal sent to control channel of manager which starts sync of all container
	SigStart = iota
	// SigStop is a signal sent to control channel of manager which stops sync of all container
	SigStop
	// SigExit is a signal sent to control channel of manager which exits manager run loop
	SigExit
	// ExitFinish is a signal from finish channel of manager indicating exit finished
	ExitFinish
	// StopFinish is a signal from finish channel of manager indicating stopping job finished
	StopFinish
	// StartFinish is a signal from finish channel of manager indicating starting job finished
	StartFinish
)

// completionWatchInterval is how often the run loop checks worker status
// transitions so that a finished sync is persisted to the checkpoint promptly,
// independently of the (possibly much longer) polling interval.
const completionWatchInterval = 200 * time.Millisecond

// idlePollInterval is the polling granularity used when config.Interval is
// zero or negative (direct construction in tests); time.NewTicker panics on
// a non-positive duration, so a safe default is used instead.
const idlePollInterval = 100 * time.Millisecond

// convergencePollInterval is the polling granularity while Exit waits for
// in-flight syncs to settle.
const convergencePollInterval = 20 * time.Millisecond

// Manager holds worker instances.
//
// The scheduler runs in a single goroutine (Run). All state that drives the
// scheduling state machine -- running/paused, pendingQueue and the last
// invoke times -- is owned by that goroutine. Start/Stop/Exit only hand
// control signals to it over controlChan and wait for the matching finish
// acknowledgement, which makes the returned call linearizable with respect
// to the state transition it requests.
type Manager struct {
	config                *config.Config
	workers               []worker.Worker
	workersLastInvokeTime map[string]time.Time
	controlChan           chan int
	finishChan            chan int

	// stateMu guards running. GetStatus reads it from HTTP/test goroutines
	// while the Run goroutine flips it while handling control signals.
	stateMu sync.RWMutex
	running bool

	// storing index of worker to launch. Only the Run goroutine touches it.
	pendingQueue []int

	// Completion tracking for triggered runs. An index is added to inflight
	// when the manager issues TriggerSync and removed once the worker's
	// busy->idle completion edge is observed (or its terminal status has
	// changed since launch, covering workers that finish inside TriggerSync
	// without ever reporting busy). This drives the post-completion
	// checkpoint and avoids periodic rewrites for workers whose status
	// contains volatile timestamps (e.g. the external stub).
	inflight  map[int]struct{}
	sawBusy   map[int]struct{}
	launchSig map[int]workerStatusSignature

	// checkpointMu serializes checkpoint file writes. The Run loop and a
	// test calling checkpoint() directly may both persist.
	checkpointMu sync.Mutex

	logger *logrus.Entry
}

// Status holds the status of a manager and its workers
// WorkerStatus: key = worker's name, value = worker's status
type Status struct {
	Running      bool
	WorkerStatus map[string]worker.Status
}

type WorkerCheckPoint struct {
	LastInvokeTime time.Time  `json:"last_invoke_time"`
	LastFinished   *time.Time `json:"last_finished,omitempty"`
	Result         *bool      `json:"result,omitempty"`
}

type CheckPoint struct {
	WorkerInfo map[string]WorkerCheckPoint `json:"worker_info"`
}

// workerStatusSignature is the subset of worker.Status that must be observed
// to decide whether a sync has finished and the checkpoint needs updating.
type workerStatusSignature struct {
	Idle         bool
	Result       bool
	LastFinished time.Time
}

// fromCheckpoint laods last invoke time from json
func fromCheckpoint(checkpointFile string) (*CheckPoint, error) {
	jsonFile, err := os.Open(checkpointFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = jsonFile.Close() }()

	data, err := io.ReadAll(jsonFile)
	if err != nil {
		return nil, err
	}

	var checkpoint CheckPoint

	err = json.Unmarshal(data, &checkpoint)
	if err != nil {
		return nil, err
	}

	return &checkpoint, nil
}

func workerFromCheckpoint(repoConfig config.RepoConfig, checkpoint *CheckPoint, name string, lastInvokeTime time.Time) (worker.Worker, error) {
	if checkpoint == nil {
		return worker.NewWorker(repoConfig, lastInvokeTime, true)
	}
	info, ok := checkpoint.WorkerInfo[name]
	if !ok {
		return worker.NewWorker(repoConfig, lastInvokeTime, true)
	}

	result := true
	if info.Result != nil {
		result = *info.Result
	}
	lastFinished := lastInvokeTime
	if info.LastFinished != nil {
		lastFinished = *info.LastFinished
	}
	return worker.NewWorker(repoConfig, lastFinished, result)
}

// checkpointAnchor returns the timestamp that should keep a restored repo
// from being re-triggered immediately. The last invoke time is the primary
// scheduling anchor; a recorded completion time that is newer (for example
// when the checkpoint was written after a successful sync) is used as well so
// that either timestamp embedded in the checkpoint proves the interval has
// not elapsed.
func checkpointAnchor(info WorkerCheckPoint) time.Time {
	anchor := info.LastInvokeTime
	if info.LastFinished != nil && info.LastFinished.After(anchor) {
		anchor = *info.LastFinished
	}
	return anchor
}

// NewManager creates a new manager with attached workers from config
func NewManager(config *config.Config) (*Manager, error) {
	logger := logrus.WithField("manager", "")
	workersLastInvokeTime := make(map[string]time.Time)
	var checkpoint *CheckPoint
	if config.Checkpoint != "" {
		loaded, err := fromCheckpoint(config.Checkpoint)
		if err != nil {
			logger.WithFields(logrus.Fields{
				"event":      "checkpoint_load_failed",
				"checkpoint": config.Checkpoint,
				"error":      err,
			}).Info("failed to parse checkpoint file, starting without checkpoint")
		} else {
			checkpoint = loaded
			for name, info := range checkpoint.WorkerInfo {
				workersLastInvokeTime[name] = checkpointAnchor(info)
			}
		}
	}
	newManager := Manager{
		config:                config,
		workers:               []worker.Worker{},
		workersLastInvokeTime: workersLastInvokeTime,
		controlChan:           make(chan int),
		finishChan:            make(chan int),
		running:               true,
		inflight:              make(map[int]struct{}),
		sawBusy:               make(map[int]struct{}),
		launchSig:             make(map[int]workerStatusSignature),
		logger:                logger,
	}
	for _, repoConfig := range config.Repos {
		if disabled, ok := repoConfig["disabled"].(bool); ok && disabled {
			continue
		}
		name, _ := repoConfig["name"].(string)
		if _, ok := newManager.workersLastInvokeTime[name]; !ok {
			newManager.workersLastInvokeTime[name] = time.Now().AddDate(-1, 0, 0)
		}
		w, err := workerFromCheckpoint(repoConfig, checkpoint, name, newManager.workersLastInvokeTime[name])
		if err != nil {
			return nil, err
		}
		newManager.workers = append(newManager.workers, w)
	}
	return &newManager, nil
}

// checkpoint atomically persists the current scheduling and worker state to
// the checkpoint file. The payload is first written to a sibling temporary
// file and then renamed over the destination, so a failed write or rename
// never truncates or corrupts the existing checkpoint: the old file stays
// in place and remains valid JSON. The returned error is non-nil when the
// checkpoint could not be persisted; callers that only drive the scheduler
// log it, while direct callers (and tests) can inspect it.
func (m *Manager) checkpoint() error {
	m.checkpointMu.Lock()
	defer m.checkpointMu.Unlock()

	if m.config == nil || m.config.Checkpoint == "" {
		// No checkpoint path configured (e.g. minimal unit-test config):
		// nothing to persist, and writing a stray ".tmp" in the working
		// directory would be misleading.
		return nil
	}

	ckptObj := &CheckPoint{WorkerInfo: make(map[string]WorkerCheckPoint)}
	for _, w := range m.workers {
		name := w.GetConfig()["name"].(string)
		status := w.GetStatus()
		lastInvokeTime, ok := m.workersLastInvokeTime[name]
		if !ok || lastInvokeTime.IsZero() {
			lastInvokeTime = time.Now().AddDate(-1, 0, 0)
		}

		result := status.Result
		lastFinished := status.LastFinished
		ckptObj.WorkerInfo[name] = WorkerCheckPoint{
			LastInvokeTime: lastInvokeTime,
			Result:         &result,
			LastFinished:   &lastFinished,
		}
	}

	file, err := json.MarshalIndent(ckptObj, "", "  ")
	if err != nil {
		return err
	}

	finalPath := m.config.Checkpoint
	tmpPath := fmt.Sprintf("%s.tmp", finalPath)

	// O_TRUNC is intentional: the temp file is our own scratch file. The
	// destination is only touched by the atomic rename below.
	tmpFile, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := tmpFile.Write(file); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		// The previous checkpoint at finalPath is untouched. Remove the
		// scratch file so a failed replacement does not accumulate debris;
		// ignoring the removal error is safe because the next write truncates
		// the same temp path.
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// saveCheckpoint calls checkpoint and records failures without disrupting the
// scheduling state machine.
func (m *Manager) saveCheckpoint(event string) {
	if err := m.checkpoint(); err != nil {
		m.logger.WithFields(logrus.Fields{
			"event": event,
			"error": err,
			"path":  m.config.Checkpoint,
		}).Error("Failed to checkpoint")
	}
}

func (m *Manager) isAlreadyInPendingQueue(workerIdx int) bool {
	for _, wk := range m.pendingQueue {
		if wk == workerIdx {
			return true
		}
	}
	return false
}

// clearPendingQueue drops every not-yet-started item. It is used when
// scheduling is paused or the manager exits: queued items were evaluated
// against an earlier instant and must not be replayed as a burst when
// scheduling resumes; resume re-evaluates due intervals from scratch.
func (m *Manager) clearPendingQueue() {
	if len(m.pendingQueue) == 0 {
		return
	}
	m.logger.WithFields(logrus.Fields{
		"event":         "pending_queue_cleared",
		"pending_queue": spew.Sprint(m.pendingQueue),
	}).Debug("clearing pending queue")
	m.pendingQueue = nil
}

// workerInterval returns the per-repo sync interval. The config value is in
// seconds; when absent or of an unexpected type the historical default of
// one year is used (such a repo is only due once, right after startup or
// after its anchor is reset).
func (m *Manager) workerInterval(w worker.Worker) time.Duration {
	cfg := w.GetConfig()
	switch v := cfg["interval"].(type) {
	case int:
		return time.Duration(v) * time.Second
	case int64:
		return time.Duration(v) * time.Second
	case float64:
		return time.Duration(v) * time.Second
	case float32:
		return time.Duration(v) * time.Second
	default:
		return time.Duration(31536000) * time.Second
	}
}

// isDue reports whether the worker's interval has elapsed since the anchor
// recorded for it (last trigger / restored checkpoint timestamp).
func (m *Manager) isDue(workerIdx int, now time.Time) bool {
	w := m.workers[workerIdx]
	name := w.GetConfig()["name"].(string)
	anchor, ok := m.workersLastInvokeTime[name]
	if !ok || anchor.IsZero() {
		anchor = time.Now().AddDate(-1, 0, 0)
	}
	return now.Sub(anchor) > m.workerInterval(w)
}

// countRunningWorkers returns how many workers currently report non-idle
// status, i.e. have a sync in flight.
func (m *Manager) countRunningWorkers() int {
	runningCnt := 0
	for _, w := range m.workers {
		if !w.GetStatus().Idle {
			runningCnt++
		}
	}
	return runningCnt
}

// launchWorkerFromPendingQueue starts up to max_allowed queued workers.
// The caller must pass a budget that already accounts for currently running
// workers, so that running + newly launched never exceeds
// config.ConcurrentLimit. Each launched worker has its invoke timestamp
// refreshed before TriggerSync, which both drives the next interval
// evaluation and is persisted in the checkpoint.
func (m *Manager) launchWorkerFromPendingQueue(max_allowed int) int {
	if max_allowed <= 0 || len(m.pendingQueue) == 0 {
		return 0
	}
	var new_idx int
	if max_allowed > len(m.pendingQueue) {
		new_idx = len(m.pendingQueue)
	} else {
		new_idx = max_allowed
	}
	m.logger.WithFields(logrus.Fields{
		"event":         "launch_worker_from_pending_queue",
		"max_allowed":   max_allowed,
		"new_idx":       new_idx,
		"pending_queue": spew.Sprint(m.pendingQueue),
	}).Debug("launch worker from pending queue")
	to_launch := m.pendingQueue[:new_idx]
	m.pendingQueue = m.pendingQueue[new_idx:]

	launched := 0
	for _, w_idx := range to_launch {
		w := m.workers[w_idx]
		wConfig := w.GetConfig()
		name := wConfig["name"].(string)
		m.logger.WithFields(logrus.Fields{
			"event":              "trigger_sync",
			"target_worker_name": name,
		}).Infof("trigger sync for worker %s from pendingQueue", name)
		m.workersLastInvokeTime[name] = time.Now()
		// Register the run for completion detection. The signature is
		// captured before triggering so a worker that finishes synchronously
		// inside TriggerSync is still recognized as completed.
		if m.inflight == nil {
			m.inflight = make(map[int]struct{})
		}
		if m.sawBusy == nil {
			m.sawBusy = make(map[int]struct{})
		}
		if m.launchSig == nil {
			m.launchSig = make(map[int]workerStatusSignature)
		}
		m.inflight[w_idx] = struct{}{}
		m.launchSig[w_idx] = m.statusSignature(w_idx)
		w.TriggerSync()
		launched++
	}
	return launched
}

// sweepCompletedRuns observes tracked runs and finalizes those whose sync has
// completed. It returns true when at least one run reached its terminal
// state, which triggers a checkpoint so completion time and result are
// persisted promptly.
func (m *Manager) sweepCompletedRuns() bool {
	if len(m.inflight) == 0 {
		return false
	}
	completed := false
	for idx := range m.inflight {
		sig := m.statusSignature(idx)
		if !sig.Idle {
			// The run has visibly started.
			m.sawBusy[idx] = struct{}{}
			continue
		}
		if _, seen := m.sawBusy[idx]; seen {
			// Busy -> idle edge: the sync finished (success or failure).
			delete(m.inflight, idx)
			delete(m.sawBusy, idx)
			delete(m.launchSig, idx)
			completed = true
			continue
		}
		// Idle without having observed busy: either the short window between
		// TriggerSync and the worker marking itself busy, or a worker that
		// executed the whole sync inside TriggerSync. In the latter case the
		// terminal status differs from the pre-launch signature.
		if launch, ok := m.launchSig[idx]; ok &&
			(launch.Result != sig.Result || !launch.LastFinished.Equal(sig.LastFinished)) {
			delete(m.inflight, idx)
			delete(m.sawBusy, idx)
			delete(m.launchSig, idx)
			completed = true
		}
	}
	return completed
}

func (m *Manager) isRunning() bool {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.running
}

func (m *Manager) setRunning(running bool) {
	m.stateMu.Lock()
	m.running = running
	m.stateMu.Unlock()
}

// schedulerTickDuration converts config.Interval (seconds between polls)
// into a ticker duration, guarding against non-positive values.
func schedulerTickDuration(intervalSeconds int) time.Duration {
	if intervalSeconds <= 0 {
		return idlePollInterval
	}
	return time.Duration(intervalSeconds) * time.Second
}

// statusSignature reads the current signature of one worker.
func (m *Manager) statusSignature(i int) workerStatusSignature {
	st := m.workers[i].GetStatus()
	return workerStatusSignature{
		Idle:         st.Idle,
		Result:       st.Result,
		LastFinished: st.LastFinished,
	}
}

// poll performs one scheduling round: count in-flight syncs, enqueue due
// idle workers (only while running), and launch queued workers within the
// concurrency budget. Completion tracking/finalization is owned by the Run
// loop's sweep calls (which persist after finalizing); poll only reads the
// tracking maps for conservative slot accounting.
func (m *Manager) poll(now time.Time) {
	m.logger.WithField("event", "poll_start").Debug("Start polling workers")

	running_worker_cnt := m.countRunningWorkers()
	// A run the manager has just triggered may not have flipped its status
	// to busy yet (or the round may follow an immediate Start evaluation).
	// Count such reserved-but-still-idle indices as occupied too, so the
	// budget below covers "running + this round about to start" and the
	// limit can never be exceeded across rounds. Entries finalized by the
	// completion sweep disappear from inflight promptly.
	reserved_idle_cnt := 0
	for idx := range m.inflight {
		if m.workers[idx].GetStatus().Idle {
			reserved_idle_cnt++
		}
	}
	occupied_cnt := running_worker_cnt + reserved_idle_cnt

	// Paused state machine: no new pending items and no launches. Workers
	// already running are untouched and finish naturally; completion
	// persistence is handled by the status watcher and the exit path.
	if !m.isRunning() {
		m.logger.WithFields(logrus.Fields{
			"event":                "poll_skipped_paused",
			"running_worker_count": running_worker_cnt,
		}).Debug("scheduler paused, skip enqueue and launch")
		return
	}

	shouldCheckpoint := false
	for i, w := range m.workers {
		wStatus := w.GetStatus()
		m.logger.WithFields(logrus.Fields{
			"event":                       "worker_status",
			"target_worker_idx":           i,
			"target_worker_idle":          wStatus.Idle,
			"target_worker_result":        wStatus.Result,
			"target_worker_last_finished": wStatus.LastFinished,
		}).Debug("worker status")
		if !wStatus.Idle {
			continue
		}
		wConfig := w.GetConfig()
		elapsed := time.Since(m.workersLastInvokeTime[wConfig["name"].(string)])
		interval := m.workerInterval(w)
		if !m.isAlreadyInPendingQueue(i) && m.isDue(i, now) {
			m.logger.WithFields(logrus.Fields{
				"event":                  "trigger_pending",
				"target_worker_name":     wConfig["name"],
				"target_worker_interval": int(interval / time.Second),
				"elapsed":                elapsed.String(),
			}).Infof("Interval of w %s (%v) elapsed, send it to pendingQueue", wConfig["name"], interval)
			m.pendingQueue = append(m.pendingQueue, i)
			shouldCheckpoint = true
		}
	}

	// Budget: ConcurrentLimit minus slots already occupied by running syncs
	// and by runs reserved in the immediately preceding rounds. The launch
	// helper starts at most the remaining budget from the queue, so the
	// total number of syncs that are running plus the ones started in this
	// round never exceeds ConcurrentLimit. Leftover indices stay queued and
	// are launched in later rounds as slots free.
	allowed := m.config.ConcurrentLimit - occupied_cnt
	launched := m.launchWorkerFromPendingQueue(allowed)
	m.logger.WithFields(logrus.Fields{
		"event":                "poll_end",
		"running_worker_count": running_worker_cnt,
		"reserved_idle_count":  reserved_idle_cnt,
		"occupied_count":       occupied_cnt,
		"allowed_slots":        allowed,
		"launched_this_round":  launched,
		"pending_queue_len":    len(m.pendingQueue),
	}).Debug("Stop polling workers")

	if shouldCheckpoint || launched > 0 {
		// Persist enqueue/invoke state. Completion results are persisted by
		// the status-change watcher once the workers finish.
		m.saveCheckpoint("checkpoint_after_poll")
	}
}

// waitForWorkersIdle blocks until every worker reports idle, i.e. all
// in-flight syncs have converged. Used by the exit flow so the final
// checkpoint records real terminal results instead of intermediate state.
func (m *Manager) waitForWorkersIdle() {
	for {
		allIdle := true
		for _, w := range m.workers {
			if !w.GetStatus().Idle {
				allIdle = false
				break
			}
		}
		if allIdle {
			return
		}
		time.Sleep(convergencePollInterval)
	}
}

// shutdown implements the graceful exit state transition: stop scheduling
// first (and discard queued, not-yet-started work), wait for in-flight
// syncs to finish naturally, then persist the final checkpoint.
func (m *Manager) shutdown() {
	m.logger.WithField("event", "exit_control_signal").Info("Exiting scheduler...")
	m.setRunning(false)
	m.clearPendingQueue()
	m.waitForWorkersIdle()
	m.saveCheckpoint("checkpoint_on_exit")
	m.logger.WithField("event", "shutdown_complete").Info("Scheduler shutdown complete")
}

// Run will block current routine
func (m *Manager) Run() {
	if m.logger == nil {
		m.logger = logrus.WithField("manager", "")
	}
	m.logger.Debugf("%p", m)

	if m.controlChan == nil {
		m.controlChan = make(chan int)
	}
	if m.finishChan == nil {
		m.finishChan = make(chan int)
	}
	if m.workersLastInvokeTime == nil {
		m.workersLastInvokeTime = make(map[string]time.Time)
	}
	if m.inflight == nil {
		m.inflight = make(map[int]struct{})
	}
	if m.sawBusy == nil {
		m.sawBusy = make(map[int]struct{})
	}
	if m.launchSig == nil {
		m.launchSig = make(map[int]workerStatusSignature)
	}

	for _, w := range m.workers {
		m.logger.WithFields(logrus.Fields{
			"event":         "call_runsync",
			"target_worker": w.GetConfig()["name"],
		}).Debugf("Calling RunSync() to w %s", w.GetConfig()["name"])
		go w.RunSync()
	}

	// Persist the restored/initial state once at startup (best effort).
	m.saveCheckpoint("checkpoint_on_startup")

	// Run one evaluation immediately so due repos start at startup instead
	// of waiting a full polling interval; subsequent rounds are tick driven.
	m.poll(time.Now())

	pollTicker := time.NewTicker(schedulerTickDuration(m.config.Interval))
	defer pollTicker.Stop()
	watchTicker := time.NewTicker(completionWatchInterval)
	defer watchTicker.Stop()

	for {
		select {
		case now := <-pollTicker.C:
			// Finalize any completions observed since the last round so the
			// running count and checkpoint are fresh before enqueue/launch.
			if m.sweepCompletedRuns() {
				m.saveCheckpoint("checkpoint_after_sync_completed")
			}
			m.poll(now)
		case <-watchTicker.C:
			if m.sweepCompletedRuns() {
				m.saveCheckpoint("checkpoint_after_sync_completed")
			}
		case sig, ok := <-m.controlChan:
			if ok {
				switch sig {
				default:
					m.logger.WithField("event", "unrecognized_control_signal").
						Warningf("Unrecognized Control Signal: %d", sig)
				case SigStart:
					// Resume scheduling. Flip the state first so concurrent
					// status reads observe Running=true as soon as Start
					// returns, then re-evaluate due repos immediately using
					// current timestamps. Pause-period backlog was discarded
					// by Stop and is never replayed.
					m.setRunning(true)
					m.clearPendingQueue()
					m.poll(time.Now())
					m.finishChan <- StartFinish
				case SigStop:
					// Pause scheduling and drop the pending queue so no
					// queued trigger can burst after a later resume. Running
					// syncs are not interrupted and finish naturally; the
					// completion watcher persists their results.
					m.setRunning(false)
					m.clearPendingQueue()
					m.finishChan <- StopFinish
				case SigExit:
					m.shutdown()
					m.logger.WithField("event", "send_exit_finish").Debug("Sending ExitFinish...")
					m.finishChan <- ExitFinish
					m.logger.WithField("event", "senf_exit_finish_end").Debug("Finished sending ExitFinish...")
					return
				}
			} else {
				m.logger.WithField("event", "control_channel_closed").Fatal("Control channel is closed!")
			}
		}
	}
}

func (m *Manager) expectChanVal(ch chan int, expected int) {
	exitMsg, ok := <-ch
	if ok {
		switch exitMsg {
		default:
			m.logger.WithFields(logrus.Fields{
				"event":        "unexpected_control_message",
				"expected_msg": expected,
				"received_msg": exitMsg,
			}).Fatalf("Unrecognized Msg: %d, expected %d", exitMsg, expected)
		case expected:
			m.logger.WithFields(logrus.Fields{
				"event":        "finish_receive_control_message",
				"expected_msg": expected,
				"received_msg": expected,
			}).Infof("Finished reading %d", expected)
		}
	} else {
		m.logger.WithField("event", "control_channel_closed").Fatalf("Channel has been closed, expected %d", expected)
	}
}

// Start resumes polling, block until the resume transition (including one
// immediate re-evaluation round) has completed. Calling it when the manager
// is already running is idempotent: it performs another due evaluation and
// acknowledges successfully instead of blocking or erroring.
func (m *Manager) Start() {
	m.controlChan <- SigStart
	m.expectChanVal(m.finishChan, StartFinish)
}

// Stop pauses polling, block until the pause transition and queue cleanup
// have completed. Calling it when the manager is already paused is
// idempotent and returns successfully. In-flight syncs are allowed to finish.
func (m *Manager) Stop() {
	m.controlChan <- SigStop
	m.expectChanVal(m.finishChan, StopFinish)
}

// Exit stops scheduling, waits for in-flight syncs to converge and
// persists the final checkpoint, then blocks until that shutdown has
// completed.
func (m *Manager) Exit() {
	m.Stop()
	m.controlChan <- SigExit
	m.expectChanVal(m.finishChan, ExitFinish)
}

// GetStatus gets status of Manager
func (m *Manager) GetStatus() *Status {
	status := Status{
		Running:      m.isRunning(),
		WorkerStatus: make(map[string]worker.Status),
	}
	for _, w := range m.workers {
		wConfig := w.GetConfig()
		wStatus := w.GetStatus()
		if hidden, ok := wConfig["hidden"].(bool); !(ok && hidden) {
			status.WorkerStatus[wConfig["name"].(string)] = wStatus
		}
	}
	return &status
}
