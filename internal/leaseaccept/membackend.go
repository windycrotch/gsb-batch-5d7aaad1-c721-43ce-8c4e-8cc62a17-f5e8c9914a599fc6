// Package leaseaccept is a self-contained acceptance harness for the worker
// lease, graceful-shutdown and result-settlement guarantees of
// internal/hostcore.
//
// MemBackend is an in-memory implementation of the hostcore.Backend and
// hostcore.Tx storage contract: it has the same claim fencing (claims and
// fence increment per claim, a fenced write changes no row for a stale
// fence and reports ErrJobGone for a missing job), transactional write
// rollback, and knobs that inject the five failure modes the acceptance
// matrix needs (retryable write errors, a total heartbeat outage, a
// database that refuses a result value, and a failed give-back write).
//
// It needs no database, driver or credentials. Run the matrix with:
//
//	go test -race -count=1 ./internal/leaseaccept/... -v
package leaseaccept

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/deepnoodle-ai/workflow"
	"github.com/deepnoodle-ai/workflow/durable"
	"github.com/deepnoodle-ai/workflow/internal/hostcore"
)

// Faults the acceptance tests inject. Each is a plain sentinel so the
// worker's errors.Is classification and the backend's Unstorable can
// recognise them.
var (
	// ErrDBBusy is a retryable database error (a connection reset or
	// SQLITE_BUSY): the worker must back off and retry inside the lease.
	ErrDBBusy = errors.New("memdb: database is busy")
	// ErrDBPartition is a total database outage for heartbeats: every
	// Renew fails until the lease runs out.
	ErrDBPartition = errors.New("memdb: database unreachable")
	// ErrDBUnavailable is a failed give-back (Release) write.
	ErrDBUnavailable = errors.New("memdb: give-back write failed")
	// ErrResultTooLarge is a hard rejection of a result the database
	// cannot store (a value over the column limit). Unstorable reports it.
	ErrResultTooLarge = errors.New("memdb: result value exceeds the column limit")
)

// SettlementRecord is one job deletion that committed inside a settlement
// transaction. The ledger is the audit trail the double-settlement invariant
// is checked against: each job ID appears at most once, with the fence that
// owned the winning claim.
type SettlementRecord struct {
	JobID int64
	RunID string
	Fence int64
	Owner string
	At    time.Time
}

// JobView is a test-facing copy of a job row.
type JobView struct {
	ID           int64
	RunID        string
	StepID       workflow.StepID
	Kind         string
	StepKind     string
	Queue        string
	Claims       int
	Fence        int64
	Owner        string
	LeaseExpires time.Time
	RunAt        time.Time
}

type memDefinition struct {
	Hash string
	Name string
	Doc  []byte
}

type memRun struct {
	Row hostcore.RunRow
	Seq int64
}

type memEvent struct {
	Seq int64
	Row hostcore.EventRow
}

type memStep struct {
	Row       hostcore.StepRow
	Status    durable.StepStatus
	Output    []byte
	Error     []byte
	SettledAt time.Time
}

type memJob struct {
	ID           int64
	RunID        string
	StepID       workflow.StepID
	Kind         string
	StepKind     string
	Queue        string
	Command      []byte
	RunAt        time.Time
	Claims       int
	Fence        int64
	Owner        string
	LeaseExpires time.Time
	CreatedAt    time.Time
}

// memState is the whole database. Write works on a deep clone and commits
// the clone only when the transaction callback returns nil, giving the
// rollback semantics a SQL transaction has.
type memState struct {
	defs      map[string]*memDefinition
	runs      map[string]*memRun
	events    map[string][]*memEvent
	steps     map[string][]*memStep
	jobs      map[int64]*memJob
	nextJobID int64
}

func newMemState() *memState {
	return &memState{
		defs:   map[string]*memDefinition{},
		runs:   map[string]*memRun{},
		events: map[string][]*memEvent{},
		steps:  map[string][]*memStep{},
		jobs:   map[int64]*memJob{},
	}
}

func cloneBytes(b []byte) []byte { return append([]byte(nil), b...) }

func (s *memState) clone() *memState {
	c := newMemState()
	c.nextJobID = s.nextJobID
	for h, d := range s.defs {
		c.defs[h] = &memDefinition{Hash: d.Hash, Name: d.Name, Doc: cloneBytes(d.Doc)}
	}
	for id, r := range s.runs {
		row := r.Row
		row.State = cloneBytes(r.Row.State)
		row.Error = cloneBytes(r.Row.Error)
		row.Outputs = cloneBytes(r.Row.Outputs)
		row.Metadata = cloneBytes(r.Row.Metadata)
		c.runs[id] = &memRun{Row: row, Seq: r.Seq}
	}
	for id, evs := range s.events {
		for _, e := range evs {
			row := e.Row
			row.Event = cloneBytes(e.Row.Event)
			c.events[id] = append(c.events[id], &memEvent{Seq: e.Seq, Row: row})
		}
	}
	for id, sts := range s.steps {
		for _, st := range sts {
			row := st.Row
			row.Params = cloneBytes(st.Row.Params)
			row.Item = cloneBytes(st.Row.Item)
			cp := *st
			cp.Row = row
			cp.Output = cloneBytes(st.Output)
			cp.Error = cloneBytes(st.Error)
			c.steps[id] = append(c.steps[id], &cp)
		}
	}
	for id, j := range s.jobs {
		jc := *j
		jc.Command = cloneBytes(j.Command)
		c.jobs[id] = &jc
	}
	return c
}

// MemBackend is the in-memory hostcore.Backend. All state access is
// serialized by mu, like a single-writer database.
type MemBackend struct {
	mu  sync.Mutex
	db  *memState
	now func() time.Time

	writeCalls atomic.Int64

	hookMu      sync.RWMutex
	writeHook   func(attempt int64) error
	renewHook   func(l hostcore.Lease) error
	releaseHook func(l hostcore.Lease, refund bool) error
	settleFault func(runID string, s hostcore.StepSettle) error

	ledgerMu sync.Mutex
	ledger   []SettlementRecord
}

// NewMemBackend opens an empty in-memory database.
func NewMemBackend() *MemBackend {
	return &MemBackend{db: newMemState(), now: func() time.Time { return time.Now().UTC() }}
}

func (b *MemBackend) clock() time.Time {
	b.mu.Lock()
	now := b.now
	b.mu.Unlock()
	return now()
}

// SetClock replaces the clock the store uses. Tests normally use real time;
// this is here for clock-controlled experiments.
func (b *MemBackend) SetClock(fn func() time.Time) {
	b.mu.Lock()
	b.now = fn
	b.mu.Unlock()
}

// SetWriteHook installs a hook invoked at the entry of every Write, with the
// 1-based total Write attempt count. Returning an error fails the whole
// transaction before its callback runs, as a connection error would.
func (b *MemBackend) SetWriteHook(f func(attempt int64) error) {
	b.hookMu.Lock()
	b.writeHook = f
	b.hookMu.Unlock()
}

// SetRenewHook installs a fault for Renew calls (the heartbeat path).
func (b *MemBackend) SetRenewHook(f func(l hostcore.Lease) error) {
	b.hookMu.Lock()
	b.renewHook = f
	b.hookMu.Unlock()
}

// SetReleaseHook installs a fault for Release calls (the give-back path).
func (b *MemBackend) SetReleaseHook(f func(l hostcore.Lease, refund bool) error) {
	b.hookMu.Lock()
	b.releaseHook = f
	b.hookMu.Unlock()
}

// SetSettleFault installs a fault evaluated inside SettleStep, so a test can
// make the database reject one specific result value.
func (b *MemBackend) SetSettleFault(f func(runID string, s hostcore.StepSettle) error) {
	b.hookMu.Lock()
	b.settleFault = f
	b.hookMu.Unlock()
}

func (b *MemBackend) getWriteHook() func(int64) error {
	b.hookMu.RLock()
	defer b.hookMu.RUnlock()
	return b.writeHook
}

func (b *MemBackend) getRenewHook() func(hostcore.Lease) error {
	b.hookMu.RLock()
	defer b.hookMu.RUnlock()
	return b.renewHook
}

func (b *MemBackend) getReleaseHook() func(hostcore.Lease, bool) error {
	b.hookMu.RLock()
	defer b.hookMu.RUnlock()
	return b.releaseHook
}

func (b *MemBackend) getSettleFault() func(string, hostcore.StepSettle) error {
	b.hookMu.RLock()
	defer b.hookMu.RUnlock()
	return b.settleFault
}

// Write runs fn against a staged copy and commits it on nil.
func (b *MemBackend) Write(ctx context.Context, fn func(hostcore.Tx) error) error {
	_ = ctx
	attempt := b.writeCalls.Add(1)
	if h := b.getWriteHook(); h != nil {
		if err := h(attempt); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	stage := b.db.clone()
	tx := &memTx{db: stage, b: b}
	if err := fn(tx); err != nil {
		return err
	}
	b.db = stage
	if len(tx.deleted) > 0 {
		b.ledgerMu.Lock()
		b.ledger = append(b.ledger, tx.deleted...)
		b.ledgerMu.Unlock()
	}
	return nil
}

// WriteCalls is the number of Write entries so far.
func (b *MemBackend) WriteCalls() int64 { return b.writeCalls.Load() }

// Ledger returns a copy of the committed job-deletion ledger.
func (b *MemBackend) Ledger() []SettlementRecord {
	b.ledgerMu.Lock()
	defer b.ledgerMu.Unlock()
	return append([]SettlementRecord(nil), b.ledger...)
}

// JobViews returns copies of a run's jobs, ordered by ID.
func (b *MemBackend) JobViews(runID string) []JobView {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []JobView
	for _, j := range b.db.jobs {
		if j.RunID != runID {
			continue
		}
		out = append(out, jobView(j))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AllJobViews returns every job row.
func (b *MemBackend) AllJobViews() []JobView {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []JobView
	for _, j := range b.db.jobs {
		out = append(out, jobView(j))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func jobView(j *memJob) JobView {
	return JobView{
		ID:           j.ID,
		RunID:        j.RunID,
		StepID:       j.StepID,
		Kind:         j.Kind,
		StepKind:     j.StepKind,
		Queue:        j.Queue,
		Claims:       j.Claims,
		Fence:        j.Fence,
		Owner:        j.Owner,
		LeaseExpires: j.LeaseExpires,
		RunAt:        j.RunAt,
	}
}

// ExpireAllLeases makes every leased job's lease look expired, as time
// passing would. It does not change owner, fence or claims.
func (b *MemBackend) ExpireAllLeases() {
	b.mu.Lock()
	defer b.mu.Unlock()
	past := b.now().Add(-time.Second)
	for _, j := range b.db.jobs {
		if !j.LeaseExpires.IsZero() {
			j.LeaseExpires = past
		}
	}
}

// Claim implements hostcore.Backend.Claim (contract rule 3).
func (b *MemBackend) Claim(ctx context.Context, req hostcore.ClaimRequest) ([]hostcore.Claimed, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.claimLocked(req)
}

func (b *MemBackend) claimLocked(req hostcore.ClaimRequest) ([]hostcore.Claimed, error) {
	at := b.now()
	due := at
	if !req.DueBy.IsZero() && req.DueBy.Before(at) {
		due = req.DueBy
	}
	queues := map[string]bool{}
	for _, q := range req.Queues {
		queues[q] = true
	}
	var candidates []*memJob
	for _, j := range b.db.jobs {
		if !queues[j.Queue] {
			continue
		}
		if j.RunAt.After(due) {
			continue
		}
		if !j.LeaseExpires.IsZero() && !j.LeaseExpires.Before(at) {
			continue // lease still live
		}
		if j.Kind == "step" {
			if r := b.db.runs[j.RunID]; r != nil && r.Row.Status == workflow.StatusPaused {
				continue // paused runs do not dispatch steps
			}
		}
		candidates = append(candidates, j)
	}
	sort.Slice(candidates, func(i, k int) bool {
		if candidates[i].RunAt.Equal(candidates[k].RunAt) {
			return candidates[i].ID < candidates[k].ID
		}
		return candidates[i].RunAt.Before(candidates[k].RunAt)
	})
	limit := len(candidates)
	if req.Limit > 0 && limit > req.Limit {
		limit = req.Limit
	}
	out := make([]hostcore.Claimed, 0, limit)
	for _, j := range candidates[:limit] {
		j.Claims++
		j.Fence++
		j.Owner = req.Owner
		j.LeaseExpires = at.Add(req.Lease)
		var cmd workflow.Command
		if err := json.Unmarshal(j.Command, &cmd); err != nil {
			return nil, fmt.Errorf("memdb: decode job %d command: %w", j.ID, err)
		}
		var hash string
		if r := b.db.runs[j.RunID]; r != nil {
			hash = r.Row.DefinitionHash
		}
		c := hostcore.Claimed{
			Lease:   hostcore.Lease{JobID: j.ID, Fence: j.Fence},
			At:      at,
			DefHash: hash,
		}
		c.Job = workflow.Job{RunID: j.RunID, Claims: j.Claims, Command: cmd}
		out = append(out, c)
	}
	return out, nil
}

// ClaimKey implements hostcore.Backend.ClaimKey.
func (b *MemBackend) ClaimKey(
	ctx context.Context, ref durable.JobRef, req hostcore.ClaimRequest,
) (*hostcore.Claimed, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	kind := hostcore.JobKind(ref)
	at := b.now()
	due := at
	if !req.DueBy.IsZero() && req.DueBy.Before(at) {
		due = req.DueBy
	}
	for _, j := range b.db.jobs {
		if j.RunID != ref.RunID || j.StepID != ref.StepID || j.Kind != kind {
			continue
		}
		queued := false
		for _, q := range req.Queues {
			if q == j.Queue {
				queued = true
			}
		}
		if !queued || j.RunAt.After(due) {
			return nil, nil
		}
		if !j.LeaseExpires.IsZero() && !j.LeaseExpires.Before(at) {
			return nil, nil
		}
		if j.Kind == "step" {
			if r := b.db.runs[j.RunID]; r != nil && r.Row.Status == workflow.StatusPaused {
				return nil, nil
			}
		}
		j.Claims++
		j.Fence++
		j.Owner = req.Owner
		j.LeaseExpires = at.Add(req.Lease)
		var cmd workflow.Command
		if err := json.Unmarshal(j.Command, &cmd); err != nil {
			return nil, fmt.Errorf("memdb: decode job %d command: %w", j.ID, err)
		}
		var hash string
		if r := b.db.runs[j.RunID]; r != nil {
			hash = r.Row.DefinitionHash
		}
		c := &hostcore.Claimed{
			Lease:   hostcore.Lease{JobID: j.ID, Fence: j.Fence},
			At:      at,
			DefHash: hash,
		}
		c.Job = workflow.Job{RunID: j.RunID, Claims: j.Claims, Command: cmd}
		return c, nil
	}
	return nil, nil
}

// JobStatus implements hostcore.Backend.JobStatus.
func (b *MemBackend) JobStatus(ctx context.Context, ref durable.JobRef) (hostcore.JobStatus, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	kind := hostcore.JobKind(ref)
	for _, j := range b.db.jobs {
		if j.RunID == ref.RunID && j.StepID == ref.StepID && j.Kind == kind {
			st := hostcore.JobStatus{
				Found:        true,
				Queue:        j.Queue,
				RunAt:        j.RunAt,
				LeaseExpires: j.LeaseExpires,
				Now:          b.now(),
			}
			if r := b.db.runs[j.RunID]; r != nil {
				st.RunPaused = r.Row.Status == workflow.StatusPaused
			}
			return st, nil
		}
	}
	return hostcore.JobStatus{Now: b.now()}, nil
}

// Now implements hostcore.Backend.Now.
func (b *MemBackend) Now(ctx context.Context) (time.Time, error) {
	_ = ctx
	return b.clock(), nil
}

// Renew implements hostcore.Backend.Renew.
func (b *MemBackend) Renew(ctx context.Context, l hostcore.Lease, d time.Duration) error {
	_ = ctx
	if h := b.getRenewHook(); h != nil {
		if err := h(l); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fencedLocked(l, func(j *memJob) {
		j.LeaseExpires = b.now().Add(d)
	})
}

// Release implements hostcore.Backend.Release (contract rules 1 and 7).
func (b *MemBackend) Release(ctx context.Context, l hostcore.Lease, refund bool) error {
	_ = ctx
	if h := b.getReleaseHook(); h != nil {
		if err := h(l, refund); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fencedLocked(l, func(j *memJob) {
		j.Owner = ""
		j.LeaseExpires = time.Time{}
		if refund && j.Claims > 0 {
			j.Claims--
		}
	})
}

// Postpone implements hostcore.Backend.Postpone.
func (b *MemBackend) Postpone(ctx context.Context, l hostcore.Lease, d time.Duration) error {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fencedLocked(l, func(j *memJob) {
		j.Owner = ""
		j.LeaseExpires = time.Time{}
		j.RunAt = b.now().Add(d)
	})
}

// fencedLocked applies mutate to the job of l when its fence matches,
// returning the contract's ErrJobGone / ErrLeaseLost otherwise. b.mu held.
func (b *MemBackend) fencedLocked(l hostcore.Lease, mutate func(*memJob)) error {
	j, ok := b.db.jobs[l.JobID]
	if !ok {
		return hostcore.ErrJobGone
	}
	if j.Fence != l.Fence {
		return hostcore.ErrLeaseLost
	}
	mutate(j)
	return nil
}

// Unstorable reports the injected hard rejection.
func (b *MemBackend) Unstorable(err error) bool { return errors.Is(err, ErrResultTooLarge) }

// DefinitionDoc implements hostcore.Backend.DefinitionDoc.
func (b *MemBackend) DefinitionDoc(ctx context.Context, hash string) ([]byte, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.db.defs[hash]
	if d == nil {
		return nil, nil
	}
	return cloneBytes(d.Doc), nil
}

// GetRun implements hostcore.Backend.GetRun.
func (b *MemBackend) GetRun(ctx context.Context, runID string) (*durable.Run, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.db.runs[runID]
	if r == nil {
		return nil, durable.ErrRunNotFound
	}
	out := &durable.Run{
		ID:             r.Row.ID,
		Workflow:       r.Row.Workflow,
		DefinitionHash: r.Row.DefinitionHash,
		Status:         r.Row.Status,
		CreatedAt:      r.Row.At,
		UpdatedAt:      r.Row.At,
	}
	if len(r.Row.State) > 0 {
		var st workflow.State
		if err := json.Unmarshal(r.Row.State, &st); err != nil {
			return nil, err
		}
		out.State = &st
	}
	if len(r.Row.Metadata) > 0 {
		var meta map[string]any
		if err := json.Unmarshal(r.Row.Metadata, &meta); err != nil {
			return nil, err
		}
		out.Metadata = meta
	}
	if !r.Row.FinishedAt.IsZero() {
		ft := r.Row.FinishedAt
		out.FinishedAt = &ft
	}
	return out, nil
}

// Events implements hostcore.Backend.Events, oldest seq first.
func (b *MemBackend) Events(ctx context.Context, runID string) ([]workflow.Event, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	evs := b.db.events[runID]
	out := make([]workflow.Event, 0, len(evs))
	for _, e := range evs {
		var ev workflow.Event
		if err := json.Unmarshal(e.Row.Event, &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

// Steps implements hostcore.Backend.Steps.
func (b *MemBackend) Steps(ctx context.Context, runID string) ([]durable.StepRecord, error) {
	_ = ctx
	b.mu.Lock()
	defer b.mu.Unlock()
	sts := b.db.steps[runID]
	out := make([]durable.StepRecord, 0, len(sts))
	for _, st := range sts {
		rec := durable.StepRecord{
			StepID:       st.Row.StepID,
			Step:         st.Row.Step,
			StepKind:     st.Row.Kind,
			Index:        st.Row.Index,
			Attempt:      st.Row.Attempt,
			Status:       st.Status,
			DispatchedAt: st.Row.DispatchedAt,
		}
		if len(st.Row.Params) > 0 {
			_ = json.Unmarshal(st.Row.Params, &rec.Params)
		}
		if len(st.Row.Item) > 0 {
			_ = json.Unmarshal(st.Row.Item, &rec.Item)
		}
		if len(st.Output) > 0 {
			_ = json.Unmarshal(st.Output, &rec.Output)
		}
		if len(st.Error) > 0 {
			var se workflow.StepError
			if err := json.Unmarshal(st.Error, &se); err == nil {
				rec.Error = &se
			}
		}
		if !st.Row.NotBefore.IsZero() {
			nb := st.Row.NotBefore
			rec.NotBefore = &nb
		}
		if !st.SettledAt.IsZero() {
			sa := st.SettledAt
			rec.SettledAt = &sa
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DispatchedAt.Equal(out[j].DispatchedAt) {
			return out[i].StepID < out[j].StepID
		}
		return out[i].DispatchedAt.Before(out[j].DispatchedAt)
	})
	return out, nil
}

// QueueStats is unused by the acceptance matrix; the contract needs it.
func (b *MemBackend) QueueStats(ctx context.Context) ([]durable.QueueStat, error) {
	_ = ctx
	return nil, nil
}

// ListRuns is unused by the acceptance matrix; the contract needs it.
func (b *MemBackend) ListRuns(ctx context.Context, q hostcore.RunQuery) ([]durable.RunSummary, error) {
	_ = ctx
	_ = q
	return []durable.RunSummary{}, nil
}

// DeleteEndedRuns is unused by the acceptance matrix; the contract needs it.
func (b *MemBackend) DeleteEndedRuns(ctx context.Context, before time.Time, limit int) (int, error) {
	_ = ctx
	_ = before
	_ = limit
	return 0, nil
}

// memTx is one transaction's view of the staged state.
type memTx struct {
	db      *memState
	b       *MemBackend
	deleted []SettlementRecord
}

func (t *memTx) LockRun(ctx context.Context, runID string) ([]byte, string, error) {
	_ = ctx
	r := t.db.runs[runID]
	if r == nil {
		return nil, "", durable.ErrRunNotFound
	}
	return cloneBytes(r.Row.State), r.Row.DefinitionHash, nil
}

func (t *memTx) DefinitionDoc(ctx context.Context, hash string) ([]byte, error) {
	_ = ctx
	d := t.db.defs[hash]
	if d == nil {
		return nil, nil
	}
	return cloneBytes(d.Doc), nil
}

func (t *memTx) InsertDefinition(ctx context.Context, hash, name string, doc []byte) error {
	_ = ctx
	if _, ok := t.db.defs[hash]; ok {
		return nil
	}
	t.db.defs[hash] = &memDefinition{Hash: hash, Name: name, Doc: cloneBytes(doc)}
	return nil
}

func (t *memTx) InsertRun(ctx context.Context, r hostcore.RunRow) (bool, error) {
	_ = ctx
	if _, ok := t.db.runs[r.ID]; ok {
		return false, nil
	}
	row := r
	row.State = cloneBytes(r.State)
	row.Error = cloneBytes(r.Error)
	row.Outputs = cloneBytes(r.Outputs)
	row.Metadata = cloneBytes(r.Metadata)
	t.db.runs[r.ID] = &memRun{Row: row, Seq: 1}
	return true, nil
}

func (t *memTx) UpdateRun(ctx context.Context, runID string, u hostcore.RunUpdate) (int64, error) {
	_ = ctx
	r := t.db.runs[runID]
	if r == nil {
		return 0, durable.ErrRunNotFound
	}
	r.Row.Status = u.Status
	r.Row.State = cloneBytes(u.State)
	r.Row.Error = cloneBytes(u.Error)
	r.Row.Outputs = cloneBytes(u.Outputs)
	r.Row.FinishedAt = u.FinishedAt
	r.Row.At = u.At
	r.Seq++
	return r.Seq, nil
}

func (t *memTx) InsertEvent(ctx context.Context, runID string, e hostcore.EventRow) error {
	_ = ctx
	row := e
	row.Event = cloneBytes(e.Event)
	t.db.events[runID] = append(t.db.events[runID], &memEvent{Seq: e.Seq, Row: row})
	return nil
}

func (t *memTx) InsertStep(ctx context.Context, runID string, s hostcore.StepRow) error {
	_ = ctx
	for _, st := range t.db.steps[runID] {
		if st.Row.StepID == s.StepID {
			return nil // rule 5: skip a row whose key exists
		}
	}
	row := s
	row.Params = cloneBytes(s.Params)
	row.Item = cloneBytes(s.Item)
	t.db.steps[runID] = append(t.db.steps[runID], &memStep{Row: row, Status: durable.StepDispatched})
	return nil
}

func (t *memTx) SettleStep(ctx context.Context, runID string, s hostcore.StepSettle) error {
	_ = ctx
	if f := t.b.getSettleFault(); f != nil {
		if err := f(runID, s); err != nil {
			return err
		}
	}
	for _, st := range t.db.steps[runID] {
		if st.Row.StepID != s.StepID || st.Status != durable.StepDispatched {
			continue
		}
		st.Status = s.Status
		st.Output = cloneBytes(s.Output)
		st.Error = cloneBytes(s.Error)
		st.SettledAt = s.At
		return nil
	}
	return nil
}

func (t *memTx) CancelSteps(ctx context.Context, runID string, stepID workflow.StepID, at time.Time) error {
	_ = ctx
	for _, st := range t.db.steps[runID] {
		if st.Status != durable.StepDispatched {
			continue
		}
		if stepID != "" && st.Row.StepID != stepID {
			continue
		}
		st.Status = durable.StepCancelled
		st.SettledAt = at
	}
	return nil
}

func (t *memTx) InsertJob(ctx context.Context, runID string, j hostcore.JobRow) error {
	_ = ctx
	for _, existing := range t.db.jobs {
		if existing.RunID == runID && existing.StepID == j.StepID && existing.Kind == j.Kind {
			return nil // rule 5: skip a row whose key exists
		}
	}
	at := t.b.now()
	runAt := j.RunAt
	if runAt.IsZero() {
		runAt = at
	}
	id := t.db.nextJobID + 1
	t.db.nextJobID = id
	queue := "timer"
	if j.Kind == "step" {
		queue = "step:" + j.StepKind
	}
	t.db.jobs[id] = &memJob{
		ID:        id,
		RunID:     runID,
		StepID:    j.StepID,
		Kind:      j.Kind,
		StepKind:  j.StepKind,
		Queue:     queue,
		Command:   cloneBytes(j.Command),
		RunAt:     runAt,
		CreatedAt: at,
	}
	return nil
}

func (t *memTx) DeleteJobs(ctx context.Context, runID string, stepID workflow.StepID) error {
	_ = ctx
	for id, j := range t.db.jobs {
		if j.RunID != runID {
			continue
		}
		if stepID != "" && j.StepID != stepID {
			continue
		}
		delete(t.db.jobs, id)
	}
	return nil
}

func (t *memTx) StepJobRunAt(
	ctx context.Context, runID string, stepID workflow.StepID,
) (time.Time, bool, error) {
	_ = ctx
	for _, j := range t.db.jobs {
		if j.RunID == runID && j.StepID == stepID && j.Kind == "step" {
			return j.RunAt, true, nil
		}
	}
	return time.Time{}, false, nil
}

func (t *memTx) DeleteJob(ctx context.Context, l hostcore.Lease) error {
	_ = ctx
	j, ok := t.db.jobs[l.JobID]
	if !ok {
		return hostcore.ErrJobGone
	}
	if j.Fence != l.Fence {
		return hostcore.ErrLeaseLost
	}
	t.deleted = append(t.deleted, SettlementRecord{
		JobID: j.ID,
		RunID: j.RunID,
		Fence: l.Fence,
		Owner: j.Owner,
		At:    t.b.now(),
	})
	delete(t.db.jobs, l.JobID)
	return nil
}

func (t *memTx) JobsWritten(ctx context.Context, runID string) error {
	_ = ctx
	_ = runID
	return nil
}

func (t *memTx) StatusChanged(ctx context.Context, runID string, status workflow.RunStatus) error {
	_ = ctx
	_ = runID
	_ = status
	return nil
}

func (t *memTx) OnFinished(ctx context.Context, f durable.Finished) error {
	_ = ctx
	_ = f
	return nil
}
