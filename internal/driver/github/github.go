// Package github is the GitHub Actions driver: runner scale sets via
// github.com/actions/scaleset (just-in-time runner registrations, long-poll
// message sessions).
package github

import (
	"context"
	"errors"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/bigbadbyte/runbox/internal/ci"
)

// Name of this driver in config (driver: github).
const Name = "github"

// Contract is the runner-image contract label value this driver needs.
const Contract = "github/v1"

func init() { ci.Register(driver{}) }

type driver struct{}

func (driver) Name() string { return Name }

func (driver) Image() ci.ImageContract { return ci.ImageContract{Contract: Contract} }

// Open authenticates and resolves the runner group. It does not create or
// change anything on GitHub; that happens in Run (ensureScaleSet).
func (driver) Open(ctx context.Context, spec ci.PoolSpec) (ci.Pool, error) {
	c, err := newClient(spec)
	if err != nil {
		return nil, err
	}
	gid, err := runnerGroupID(ctx, c, spec.Group)
	if err != nil {
		return nil, err
	}
	return &Pool{spec: spec, client: c, groupID: gid, log: slog.Default().With("profile", spec.Profile, "driver", Name)}, nil
}

// Pool is one GitHub runner scale set.
type Pool struct {
	spec    ci.PoolSpec
	client  *scaleset.Client
	groupID int
	log     *slog.Logger

	mu      sync.Mutex
	set     *scaleset.RunnerScaleSet
	session *scaleset.MessageSessionClient

	restOnce sync.Once // run ref facts (rfc GHA-032): REST client, created on first use
	rest     *restClient
}

// WithLogger sets the pool's logger.
func (p *Pool) WithLogger(l *slog.Logger) { p.log = l }

// Info implements ci.Pool.
func (p *Pool) Info() ci.PoolInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	info := ci.PoolInfo{Driver: Name, Name: p.spec.Name}
	if p.set != nil {
		info.ID = strconv.Itoa(p.set.ID)
		info.Labels = labelNames(p.set.Labels)
	}
	return info
}

// Run ensures the scale set exists with the configured labels, opens a message
// session and delivers events until ctx ends or the session fails.
func (p *Pool) Run(ctx context.Context, h ci.Handler) error {
	set, err := p.ensureScaleSet(ctx)
	if err != nil {
		return err
	}
	p.client.SetSystemInfo(sysInfo(p.spec.Version, set.ID))
	host, _ := os.Hostname()
	// Session owner must be unique per profile on this host.
	session, err := openSession(ctx, p.client, set.ID, host+"/"+p.spec.Profile, p.log)
	if err != nil {
		return err
	}
	defer session.Close(context.WithoutCancel(ctx))
	p.mu.Lock()
	p.set, p.session = set, session
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.session = nil
		p.mu.Unlock()
	}()

	l, err := listener.New(session, listener.Config{ScaleSetID: set.ID, MaxRunners: p.spec.MaxRunners, Logger: p.log.With("component", "listener")})
	if err != nil {
		return err
	}
	p.log.Info("listening", "scaleSet", set.Name, "id", set.ID, "labels", strings.Join(labelNames(set.Labels), ","), "max", p.spec.MaxRunners)
	return l.Run(ctx, adapter{h: h, cap: l})
}

// capacitySetter is the listener's live capacity (sent on every poll).
type capacitySetter interface{ SetMaxRunners(int) }

// adapter converts scale set messages into ci.Events and, when the handler
// advertises a capacity (rfc GHA-041), hands it to the listener: GitHub reads
// it from the next poll (X-ScaleSetMaxCapacity).
type adapter struct {
	h   ci.Handler
	cap capacitySetter
}

func (a adapter) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if err := a.h.HandleEvent(ctx, ToEvent(msg)); err != nil {
		return err
	}
	if ad, ok := a.h.(ci.CapacityAdvertiser); ok && a.cap != nil {
		a.cap.SetMaxRunners(ad.Capacity())
	}
	return nil
}

// ToEvent converts a scale set message (nil = poll timeout) to a ci.Event.
func ToEvent(msg *scaleset.RunnerScaleSetMessage) ci.Event {
	ev := ci.Event{Demand: -1}
	if msg == nil {
		return ev
	}
	if msg.Statistics != nil {
		ev.Demand = msg.Statistics.TotalAssignedJobs
	}
	for _, j := range msg.JobAvailableMessages {
		ev.Available = append(ev.Available, ci.Offer{Ref: strconv.FormatInt(j.RunnerRequestID, 10), Job: job(j.JobMessageBase)})
	}
	for _, j := range msg.JobAssignedMessages {
		ev.Assigned = append(ev.Assigned, ci.Offer{Ref: strconv.FormatInt(j.RunnerRequestID, 10), Job: job(j.JobMessageBase)})
	}
	for _, j := range msg.JobStartedMessages {
		ev.Started = append(ev.Started, ci.RunnerJob{Runner: j.RunnerName, Job: job(j.JobMessageBase)})
	}
	for _, j := range msg.JobCompletedMessages {
		ev.Completed = append(ev.Completed, ci.RunnerJob{Runner: j.RunnerName, Result: strings.ToLower(j.Result), Job: job(j.JobMessageBase)})
	}
	return ev
}

func job(b scaleset.JobMessageBase) ci.Job {
	return ci.Job{ID: b.JobID, Name: b.JobDisplayName, Owner: b.OwnerName, Repository: b.RepositoryName,
		WorkflowRef: b.JobWorkflowRef, QueuedAt: b.QueueTime, AssignedAt: b.RunnerAssignTime, PoolAssignedAt: b.ScaleSetAssignTime,
		RunID: runIDString(b.WorkflowRunID), Event: b.EventName}
}

// Accept implements ci.Pool (AcquireJobs).
func (p *Pool) Accept(ctx context.Context, refs []string) error {
	p.mu.Lock()
	s := p.session
	p.mu.Unlock()
	if s == nil {
		return errors.New("no active session")
	}
	ids := make([]int64, 0, len(refs))
	for _, r := range refs {
		id, err := strconv.ParseInt(r, 10, 64)
		if err != nil {
			return fmt.Errorf("bad job ref %q", r)
		}
		ids = append(ids, id)
	}
	_, err := s.AcquireJobs(ctx, ids)
	return err
}

// EnvJITConfig is the env var the actions runner reads its JIT config from.
const EnvJITConfig = "ACTIONS_RUNNER_INPUT_JITCONFIG"

// Register implements ci.Pool (GenerateJitRunnerConfig).
func (p *Pool) Register(ctx context.Context, runnerName string) (ci.Registration, error) {
	p.mu.Lock()
	set := p.set
	p.mu.Unlock()
	if set == nil {
		return ci.Registration{}, errors.New("scale set not ready")
	}
	jit, err := p.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: runnerName}, set.ID)
	if err != nil {
		return ci.Registration{}, err
	}
	reg := ci.Registration{Env: map[string]string{EnvJITConfig: jit.EncodedJITConfig}}
	if jit.Runner != nil {
		reg.ID = strconv.Itoa(jit.Runner.ID)
	}
	return reg, nil
}

// Revoke implements ci.Pool (RemoveRunner).
func (p *Pool) Revoke(ctx context.Context, id string) error {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("bad runner id %q", id)
	}
	err = p.client.RemoveRunner(ctx, n)
	if errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.RunnerNotFoundError) {
		return nil
	}
	return err
}

// Delete implements ci.Pool (DeleteRunnerScaleSet).
func (p *Pool) Delete(ctx context.Context) error {
	set, err := p.client.GetRunnerScaleSet(ctx, p.groupID, p.spec.Name)
	if err != nil {
		return err
	}
	if set == nil {
		return nil
	}
	p.log.Warn("deleting scale set", "id", set.ID, "name", set.Name)
	return p.client.DeleteRunnerScaleSet(ctx, set.ID)
}

// sessionRetryDelay is the wait between openSession attempts after a session
// conflict. It is a variable only so tests can shorten it; production code
// never changes it.
var sessionRetryDelay = 30 * time.Second

// openSession creates the message session. A crashed previous instance leaves a
// session behind that GitHub reports as a conflict until it expires; retry.
func openSession(ctx context.Context, client *scaleset.Client, setID int, owner string, log *slog.Logger) (*scaleset.MessageSessionClient, error) {
	deadline := time.Now().Add(10 * time.Minute)
	for {
		s, err := client.MessageSessionClient(ctx, setID, owner)
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, scaleset.ConflictError) || time.Now().After(deadline) {
			return nil, fmt.Errorf("open message session: %w", err)
		}
		log.Warn("previous session still active, retrying in 30s", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sessionRetryDelay):
		}
	}
}

// clientOptions are extra options passed to every scaleset client newClient
// builds. It is empty in production; tests set it to inject an
// httptest-backed HTTP client and fast retries.
var clientOptions []scaleset.HTTPOption

func newClient(spec ci.PoolSpec) (*scaleset.Client, error) {
	c := spec.Credentials
	if c.AppID != "" {
		return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: spec.URL,
			GitHubAppAuth:   scaleset.GitHubAppAuth{ClientID: c.AppID, InstallationID: c.InstallationID, PrivateKey: c.PrivateKey},
			SystemInfo:      sysInfo(spec.Version, 0),
		}, clientOptions...)
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: spec.URL, PersonalAccessToken: c.Token, SystemInfo: sysInfo(spec.Version, 0),
	}, clientOptions...)
}

func runnerGroupID(ctx context.Context, c *scaleset.Client, name string) (int, error) {
	if name == "" || name == scaleset.DefaultRunnerGroup {
		return 1, nil
	}
	g, err := c.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("runner group %q: %w", name, err)
	}
	return g.ID, nil
}

// ensureScaleSet reuses an existing scale set with this name (keeping queued jobs
// across restarts) or creates it, and keeps its labels in sync with the config.
func (p *Pool) ensureScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	c, spec, log := p.client, p.spec, p.log
	want := make([]scaleset.Label, 0, len(spec.Labels))
	for _, l := range spec.Labels {
		want = append(want, scaleset.Label{Name: l})
	}
	existing, err := c.GetRunnerScaleSet(ctx, p.groupID, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("get scale set: %w", err)
	}
	var set *scaleset.RunnerScaleSet
	switch {
	case existing == nil:
		log.Info("creating scale set", "name", spec.Name, "labels", spec.Labels)
		if set, err = p.createScaleSet(ctx, want); err != nil {
			return nil, fmt.Errorf("create scale set: %w", err)
		}
	case !sameLabels(existing.Labels, want):
		if set, err = p.relabelScaleSet(ctx, existing, want); err != nil {
			return nil, err
		}
	default:
		return existing, nil
	}
	return p.readBackScaleSet(ctx, set.ID)
}

// createScaleSet creates the scale set with the given labels (runner
// self-update disabled).
func (p *Pool) createScaleSet(ctx context.Context, want []scaleset.Label) (*scaleset.RunnerScaleSet, error) {
	return p.client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name: p.spec.Name, RunnerGroupID: p.groupID, Labels: want, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
}

// relabelScaleSet replaces existing with a new scale set carrying want.
// GitHub ignores label changes on PATCH (verified 2026-10-30); labels only
// take effect at creation. Recreate the scale set, but only while it has no
// runners, so no running job is cut off. Queued jobs are re-matched by GitHub.
func (p *Pool) relabelScaleSet(ctx context.Context, existing *scaleset.RunnerScaleSet, want []scaleset.Label) (*scaleset.RunnerScaleSet, error) {
	spec := p.spec
	busy, err := p.busyRunners(ctx, existing)
	if err != nil {
		return nil, err
	}
	if busy > 0 {
		return nil, fmt.Errorf("scale set %q labels %s differ from config %s, but %d runners still exist; "+
			"let them finish, then restart (or run with -delete-scaleset)",
			existing.Name, strings.Join(labelNames(existing.Labels), ","), strings.Join(spec.Labels, ","), busy)
	}
	p.log.Warn("labels changed: recreating scale set (GitHub does not apply label updates)",
		"from", labelNames(existing.Labels), "to", spec.Labels, "oldID", existing.ID)
	if err := p.client.DeleteRunnerScaleSet(ctx, existing.ID); err != nil {
		return nil, fmt.Errorf("delete scale set for relabel: %w", err)
	}
	set, err := p.createScaleSet(ctx, want)
	if err != nil {
		return nil, fmt.Errorf("recreate scale set: %w", err)
	}
	return set, nil
}

// busyRunners is the larger of the runners GitHub reports for existing and
// the live runner containers (if spec.LiveRunners is set).
func (p *Pool) busyRunners(ctx context.Context, existing *scaleset.RunnerScaleSet) (int, error) {
	busy := 0
	if st := existing.Statistics; st != nil {
		busy = max(st.TotalRegisteredRunners, st.TotalBusyRunners)
	}
	if p.spec.LiveRunners != nil {
		n, err := p.spec.LiveRunners(ctx)
		if err != nil {
			return 0, fmt.Errorf("list runner containers: %w", err)
		}
		busy = max(busy, n)
	}
	return busy, nil
}

// readBackScaleSet reads back what GitHub actually stored (it may drop
// labels silently) and logs whether all configured labels were kept.
func (p *Pool) readBackScaleSet(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	stored, err := p.client.GetRunnerScaleSetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read back scale set: %w", err)
	}
	if missing := MissingLabels(labelNames(stored.Labels), p.spec.Labels); len(missing) > 0 {
		p.log.Warn("GitHub did not keep some configured labels; jobs requesting them will not be routed here",
			"missing", strings.Join(missing, ","), "stored", labelNames(stored.Labels))
	} else {
		p.log.Info("scale set labels confirmed by GitHub", "labels", labelNames(stored.Labels))
	}
	return stored, nil
}

// MissingLabels returns want entries not in stored (case-insensitive).
func MissingLabels(stored, want []string) []string {
	have := map[string]bool{}
	for _, l := range stored {
		have[strings.ToLower(l)] = true
	}
	var out []string
	for _, l := range want {
		if !have[strings.ToLower(l)] {
			out = append(out, l)
		}
	}
	return out
}

func sameLabels(a, b []scaleset.Label) bool {
	return len(a) == len(b) && len(MissingLabels(labelNames(a), labelNames(b))) == 0
}

func labelNames(ls []scaleset.Label) []string {
	n := make([]string, len(ls))
	for i, l := range ls {
		n[i] = l.Name
	}
	return n
}

func sysInfo(version string, id int) scaleset.SystemInfo {
	return scaleset.SystemInfo{System: brand.Name, Subsystem: "docker-sysbox", Version: version, CommitSHA: "NA", ScaleSetID: id}
}

func runIDString(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}
