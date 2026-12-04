// Package ci is the contract between the CI-system drivers (GitHub Actions
// today; GitLab, Bitbucket, Jenkins... later) and the generic parts of the
// daemon: scaler, container runtime, volumes, metrics.
//
// A driver turns one configured profile into a Pool. A Pool:
//   - registers whatever the CI system needs (a GitHub scale set, a GitLab
//     runner, ...) and keeps it in sync with the config,
//   - delivers demand + job lifecycle events to a Handler (Run),
//   - issues a single-use registration for each runner container the scaler
//     starts, and revokes registrations of runners that never took a job.
//
// The scaler only ever sees the neutral types below; no driver types leak.
package ci

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Job identifies a CI job. Fields a CI system doesn't have stay empty.
type Job struct {
	ID          string    // CI-system job id
	Name        string    // display name
	Owner       string    // org / group / workspace that owns the repository
	Repository  string    // repository name (without owner)
	WorkflowRef string    // pipeline definition reference, driver-specific format
	QueuedAt    time.Time // zero if unknown
	AssignedAt  time.Time // when the CI system assigned it to a runner; zero if unknown
	// PoolAssignedAt: when the CI system handed it to this pool (GitHub:
	// scaleSetAssignTime); zero if unknown.
	PoolAssignedAt time.Time
	// RunID: the pipeline run the job belongs to (GitHub: workflowRunId, the
	// number in /actions/runs/<id>); "" if unknown. Event: what triggered
	// it (GitHub eventName: push, pull_request, ...).
	RunID, Event string
}

// Event is one notification from a Pool's Run loop. Exactly one of the job
// slices / fields is meaningful per kind; Demand is set on every event the CI
// system reports it with.
type Event struct {
	// Demand: total jobs currently assigned to this pool (queued + running),
	// or -1 when this event carries no demand information.
	Demand int
	// Available jobs offered to this pool; the Handler must Accept them.
	Available []Offer
	// Assigned: jobs the CI system assigned to this pool directly (GitHub:
	// JobAssigned; no Accept needed). Known before a runner starts them.
	Assigned []Offer
	// Started: a runner picked up a job.
	Started []RunnerJob
	// Completed: a runner finished a job (any result).
	Completed []RunnerJob
}

// Offer is a job the pool may take.
type Offer struct {
	Ref string // opaque, passed back to Pool.Accept
	Job Job
}

// RunnerJob ties a job to the runner that runs it.
type RunnerJob struct {
	Runner string // runner name as given to Pool.Register
	Result string // Completed only: success | failure | cancelled | ... (driver vocabulary, lower-case)
	Job    Job
}

// Handler consumes pool events. HandleEvent is never called concurrently.
// Returning an error stops Run; the event is redelivered after the pool is
// restarted, so handlers must be idempotent.
type Handler interface {
	HandleEvent(ctx context.Context, ev Event) error
}

// CapacityAdvertiser is an optional Handler: how many jobs the pool should be
// given (rfc GHA-041). Drivers that can tell their CI system ask it after
// every event, before the next poll; others ignore it.
type CapacityAdvertiser interface {
	Capacity() int
}

// Registration is what a runner container needs to join the CI system for
// exactly one job. Env is injected into the container verbatim.
type Registration struct {
	ID  string            // CI-system runner id (for Revoke); may be empty
	Env map[string]string // e.g. ACTIONS_RUNNER_INPUT_JITCONFIG
}

// Pool is one profile's connection to a CI system.
type Pool interface {
	// Info describes the pool (for logs and metrics).
	Info() PoolInfo
	// Run delivers events to h until ctx ends or an error occurs. The first
	// event must carry the current Demand. Run may be called again after it
	// returned (the daemon restarts failed pools with backoff).
	Run(ctx context.Context, h Handler) error
	// Accept claims offered jobs (GitHub: AcquireJobs). Drivers without an
	// explicit claim step return nil.
	Accept(ctx context.Context, refs []string) error
	// Register creates a single-use registration for a new runner.
	Register(ctx context.Context, runnerName string) (Registration, error)
	// Revoke removes a registration that never ran a job. Unknown ids are no error.
	Revoke(ctx context.Context, id string) error
	// Delete removes everything the pool registered in the CI system.
	Delete(ctx context.Context) error
}

// RefFacts is an optional Pool ability (rfc GHA-032): the trusted git facts
// of a workflow run, read from the CI system's API (never from the job).
// Drivers without it can't serve refresh rules on refs.
type RefFacts interface {
	// RunRef returns the run's ref facts. owner/repo identify the
	// repository the job ran in; runID is Job.RunID.
	RunRef(ctx context.Context, owner, repo, runID string) (RunRef, error)
	// CheckRefAccess fails, naming the missing permission, when RunRef
	// can't work for owner/repo (preflight).
	CheckRefAccess(ctx context.Context, owner, repo string) error
}

// RunRef: a run's git ref facts.
type RunRef struct {
	Ref       string // refs/heads/<branch> or refs/tags/<tag>; "" if unknown
	Protected bool   // the branch is protected (false for tags and forks)
	Fork      bool   // the run's head is in another repository (fork PR)
}

// PoolInfo describes a pool.
type PoolInfo struct {
	Driver string   // e.g. "github"
	Name   string   // pool / scale set name
	ID     string   // CI-system id
	Labels []string // routing labels as stored by the CI system
}

// Image is the runner-image contract a driver requires. The container runtime
// is shared, but each CI system needs its own agent in the image.
type ImageContract struct {
	// Label that runner images declare, e.g. io.github.bigbadbyte.runbox.contract=github/v1.
	// Empty = no check.
	Contract string
}

// Driver creates pools. Drivers register themselves in init().
type Driver interface {
	Name() string
	// Image returns the runner-image contract for this driver.
	Image() ImageContract
	// Open validates the profile's settings and connects (no side effects in
	// the CI system beyond authentication checks).
	Open(ctx context.Context, spec PoolSpec) (Pool, error)
}

// PoolSpec is the driver-agnostic part of a profile a driver needs.
type PoolSpec struct {
	Profile     string
	Name        string
	Labels      []string
	MaxRunners  int
	Group       string // runner group / tag scope, driver-specific meaning
	URL         string
	Credentials Credentials
	Version     string // daemon version (user agents)
	// Inspect lets the driver check for live runners of this pool before
	// destructive changes (e.g. recreating a GitHub scale set).
	LiveRunners func(ctx context.Context) (int, error)
}

// Credentials are driver-agnostic secrets; each driver documents which it uses.
type Credentials struct {
	AppID          string // GitHub App client/app id
	InstallationID int64
	PrivateKey     string
	Token          string // PAT / runner token / API token
}

var (
	mu      sync.RWMutex
	drivers = map[string]Driver{}
)

// ErrUnknownDriver is returned by Get for unregistered names.
var ErrUnknownDriver = errors.New("unknown CI driver")

// Register makes a driver available by name. Panics on duplicates.
func Register(d Driver) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := drivers[d.Name()]; dup {
		panic("ci: duplicate driver " + d.Name())
	}
	drivers[d.Name()] = d
}

// Get returns a registered driver.
func Get(name string) (Driver, error) {
	mu.RLock()
	defer mu.RUnlock()
	d, ok := drivers[name]
	if !ok {
		return nil, fmt.Errorf("%w %q (available: %v)", ErrUnknownDriver, name, namesLocked())
	}
	return d, nil
}

// Names lists registered drivers, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	return namesLocked()
}

func namesLocked() []string {
	out := make([]string, 0, len(drivers))
	for n := range drivers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
