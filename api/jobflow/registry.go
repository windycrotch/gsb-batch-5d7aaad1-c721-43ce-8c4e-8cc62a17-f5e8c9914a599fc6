package jobflow

import (
	"sync"
	"time"

	"github.com/alfg/openencoder/api/types"
)

// Registry tracks executions running inside this process so the API can
// cooperatively signal cancellation and wait for an old attempt to stop
// before a restart is enqueued. In a multi-process deployment the database
// generation fence is the cross-process guarantee; the registry only makes
// same-process ordering deterministic (and powers tests).
type Registry struct {
	mu    sync.Mutex
	execs map[string]*Execution
}

// NewRegistry creates an empty execution registry.
func NewRegistry() *Registry {
	return &Registry{execs: make(map[string]*Execution)}
}

// DefaultRegistry is the process-wide registry shared by the wired server
// and worker. Tests may install their own.
var DefaultRegistry = NewRegistry()

func (r *Registry) Register(e *Execution) {
	if r == nil || e == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execs[e.GUID()] = e
}

func (r *Registry) Unregister(e *Execution) {
	if r == nil || e == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.execs[e.GUID()]; ok && cur == e {
		delete(r.execs, e.GUID())
	}
}

// Get returns the execution currently registered for guid, if any.
func (r *Registry) Get(guid string) *Execution {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.execs[guid]
}

// RequestCancel signals the in-process execution for guid to stop
// cooperatively. The authoritative cancellation is the database status flip
// performed by Service.Cancel.
func (r *Registry) RequestCancel(guid string) {
	if e := r.Get(guid); e != nil {
		e.RequestStop()
	}
}

// WaitStopped waits until the execution registered for guid with the given
// generation has fully exited, or the timeout elapses. It returns true when
// no matching execution is registered or it stopped in time.
func (r *Registry) WaitStopped(guid string, generation int64, timeout time.Duration) bool {
	e := r.Get(guid)
	if e == nil {
		return true
	}
	if e.Generation() != generation {
		// A newer attempt is already registered; the requested old
		// generation is no longer the tracked execution.
		return true
	}
	select {
	case <-e.Done():
		return true
	case <-time.After(timeout):
		return false
	}
}

// Execution is the worker-side guard for one delivery of a queue message.
// All status and progress writes from the execution go through it so the
// shared rules and generation fence are enforced at the real worker entry.
type Execution struct {
	repo       Repository
	record     *types.Job
	generation int64

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	doneOnce sync.Once

	registry *Registry
}

// StartExecution validates a delivered queue message against the current
// database state and returns the execution guard. It returns (nil, nil)
// when the message must be acknowledged without running anything: the job
// is missing, the message generation is stale, or the job is already
// terminal/non-live (including cancelled).
func StartExecution(repo Repository, guid string, messageGeneration int64, registry *Registry) (*Execution, error) {
	job, err := repo.GetJobByGUID(guid)
	if err != nil {
		return nil, err
	}
	if job == nil || job.ID == 0 {
		return nil, nil
	}

	// Messages produced before generation fencing existed carry no
	// generation; treat them as attempt 1, matching the column default.
	msgGen := messageGeneration
	if msgGen == 0 {
		msgGen = 1
	}
	if job.Generation != msgGen {
		return nil, nil
	}
	if IsTerminal(job.Status) || !IsLive(job.Status) {
		return nil, nil
	}

	e := &Execution{
		repo:       repo,
		record:     job,
		generation: job.Generation,
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		registry:   registry,
	}
	if registry != nil {
		registry.Register(e)
	}
	return e, nil
}

// GUID returns the job guid.
func (e *Execution) GUID() string { return e.record.GUID }

// Generation returns the fenced attempt generation.
func (e *Execution) Generation() int64 { return e.generation }

// Record returns the job snapshot taken at start.
func (e *Execution) Record() *types.Job { return e.record }

// RequestStop signals the execution's cooperative stop channel.
func (e *Execution) RequestStop() {
	e.stopOnce.Do(func() { close(e.stopCh) })
}

// StopChan is closed when an in-process cancel/restart signals stop.
func (e *Execution) StopChan() <-chan struct{} { return e.stopCh }

// Done is closed when the execution has fully finished (Finish called).
func (e *Execution) Done() <-chan struct{} { return e.doneCh }

// Finish unregisters the execution and closes Done. Call exactly once when
// the worker handler returns.
func (e *Execution) Finish() {
	e.doneOnce.Do(func() {
		if e.registry != nil {
			e.registry.Unregister(e)
		}
		close(e.doneCh)
	})
}

// Transition performs a fenced stage status write. It returns
// ErrExecutionSuperseded when the fence rejected the write (the job was
// cancelled or a newer generation took over); callers must abort the
// pipeline without further writes.
func (e *Execution) Transition(to string) error {
	applied, err := e.repo.TransitionJobStatusFenced(e.GUID(), e.generation, to, LiveStatuses...)
	if err != nil {
		return err
	}
	if !applied {
		return ErrExecutionSuperseded
	}
	e.record.Status = to
	return nil
}

// TryTransition is like Transition but reports whether the write applied
// without returning the superseded sentinel.
func (e *Execution) TryTransition(to string) bool {
	return e.Transition(to) == nil
}

// WriteProgress performs the fenced progress/speed/fps update. When the
// write is rejected the caller must stop the encoder and abort.
func (e *Execution) WriteProgress(progress float64, speed string, fps float64) (bool, error) {
	return e.repo.WriteEncodeProgressFenced(e.GUID(), e.generation, progress, speed, fps)
}

// WriteTransferProgress performs a fenced progress-only update.
func (e *Execution) WriteTransferProgress(progress float64) (bool, error) {
	return e.repo.WriteTransferProgressFenced(e.GUID(), e.generation, progress)
}

// Alive reports whether this generation still owns a live job.
func (e *Execution) Alive() (bool, error) {
	return e.repo.JobExecutionAlive(e.GUID(), e.generation)
}
