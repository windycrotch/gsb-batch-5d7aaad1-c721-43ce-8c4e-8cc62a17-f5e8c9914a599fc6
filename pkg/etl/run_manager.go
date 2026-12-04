package etl

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// RunStatus is the lifecycle phase of a single ETL run.
type RunStatus string

const (
	RunStatusQueued  RunStatus = "queued"
	RunStatusRunning RunStatus = "running"
	RunStatusSuccess RunStatus = "success"
	RunStatusFailed  RunStatus = "failed"
)

// Terminal reports whether the run has converged to a final state — a run
// must never stay in queued/running forever once it ends.
func (s RunStatus) Terminal() bool {
	return s == RunStatusSuccess || s == RunStatusFailed
}

// Trigger origins, recorded on each run so the dashboard/API can tell a
// manual click apart from the cron schedule or the boot check.
const (
	TriggerManual = "manual"
	TriggerCron   = "cron"
	TriggerBoot   = "boot"
)

// Run is one ETL execution, from acceptance to terminal state.
type Run struct {
	ID         string     `json:"id"`
	Trigger    string     `json:"trigger"` // manual | cron | boot
	Status     RunStatus  `json:"status"`
	QueuedAt   time.Time  `json:"queued_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

func (r *Run) clone() *Run {
	c := *r
	return &c
}

var (
	// ErrRunInProgress is the distinguishable answer a duplicate trigger
	// gets: only one run exists at a time, and a second trigger never
	// spawns a parallel download/import.
	ErrRunInProgress = errors.New("já existe uma execução do ETL em andamento")
	// ErrShuttingDown is what triggers get once the process received a
	// stop signal: no new runs are accepted while draining.
	ErrShuttingDown = errors.New("o serviço está em desligamento e não aceita novas execuções do ETL")
)

// runHistoryLimit bounds how many finished runs are kept for querying.
// In-memory on purpose: run state is scoped to the life of the process, so
// after a restart nothing can be misreported as still running — a run that
// was in flight when the process died simply isn't there anymore (the files
// it had already imported remain recorded in the database, so the next run
// resumes where it stopped instead of redoing the work).
const runHistoryLimit = 50

// RunManager owns the ETL run lifecycle: it accepts triggers, guarantees a
// single run at a time, drives each run through queued → running →
// success/failed, and supports graceful shutdown (stop accepting, wait for
// the active run to drain).
type RunManager struct {
	runFn func() error

	mu       sync.Mutex
	runs     []*Run // oldest → newest, bounded at runHistoryLimit
	active   *Run
	stopping bool
	idle     chan struct{} // closed while no run is active; recreated on Trigger
	seq      int
}

// NewRunManager wraps the function that executes one ETL run (typically
// Pipeline.Run).
func NewRunManager(runFn func() error) *RunManager {
	idle := make(chan struct{})
	close(idle)
	return &RunManager{runFn: runFn, idle: idle}
}

// Trigger accepts a new run and starts it in the background. The returned
// run is in queued state; poll Get/List/Current to follow it. Returns
// ErrRunInProgress if a run is already active, or ErrShuttingDown once
// BeginShutdown was called — in both cases no new run is created.
func (m *RunManager) Trigger(trigger string) (*Run, error) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil, ErrShuttingDown
	}
	if m.active != nil {
		m.mu.Unlock()
		return nil, ErrRunInProgress
	}

	m.seq++
	now := time.Now()
	run := &Run{
		ID:       fmt.Sprintf("run-%s-%04d", now.Format("20060102-150405"), m.seq),
		Trigger:  trigger,
		Status:   RunStatusQueued,
		QueuedAt: now,
	}
	m.active = run
	m.idle = make(chan struct{})
	m.runs = append(m.runs, run)
	if len(m.runs) > runHistoryLimit {
		m.runs = m.runs[len(m.runs)-runHistoryLimit:]
	}
	m.mu.Unlock()

	go m.execute(run)
	return run.clone(), nil
}

// execute drives one run to its terminal state. The deferred status update
// guarantees convergence: success, failure, and even a panic inside runFn
// all end in a terminal state with FinishedAt set — never stuck "running".
func (m *RunManager) execute(run *Run) {
	started := time.Now()
	m.mu.Lock()
	run.Status = RunStatusRunning
	run.StartedAt = &started
	m.mu.Unlock()

	log.Printf("[ETL] Execução %s iniciada (origem: %s).", run.ID, run.Trigger)

	var runErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				runErr = fmt.Errorf("panic durante a execução do ETL: %v", r)
			}
		}()
		runErr = m.runFn()
	}()

	finished := time.Now()
	m.mu.Lock()
	run.FinishedAt = &finished
	if runErr != nil {
		run.Status = RunStatusFailed
		run.Error = runErr.Error()
	} else {
		run.Status = RunStatusSuccess
	}
	m.active = nil
	close(m.idle)
	m.mu.Unlock()

	if runErr != nil {
		log.Printf("[ETL] Execução %s FALHOU após %v: %v", run.ID, finished.Sub(started), runErr)
	} else {
		log.Printf("[ETL] Execução %s concluída com SUCESSO em %v.", run.ID, finished.Sub(started))
	}
}

// Current returns the active run, or nil when idle.
func (m *RunManager) Current() *Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return nil
	}
	return m.active.clone()
}

// Get returns one run by ID, or nil if unknown (or already evicted from the
// bounded history).
func (m *RunManager) Get(id string) *Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		if m.runs[i].ID == id {
			return m.runs[i].clone()
		}
	}
	return nil
}

// List returns known runs, newest first.
func (m *RunManager) List() []*Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Run, 0, len(m.runs))
	for i := len(m.runs) - 1; i >= 0; i-- {
		out = append(out, m.runs[i].clone())
	}
	return out
}

// BeginShutdown makes Trigger refuse new runs with ErrShuttingDown.
// Idempotent; the active run (if any) is left untouched — use Wait to drain
// it.
func (m *RunManager) BeginShutdown() {
	m.mu.Lock()
	m.stopping = true
	m.mu.Unlock()
}

// Wait blocks until no run is active or the timeout elapses, reporting
// whether the manager drained. After a false return the process may exit
// anyway — the interrupted run leaves no stale "running" state behind
// because run state is in-memory only (see runHistoryLimit).
func (m *RunManager) Wait(timeout time.Duration) bool {
	m.mu.Lock()
	idle := m.idle
	m.mu.Unlock()

	select {
	case <-idle:
		return true
	case <-time.After(timeout):
		return false
	}
}
