package main

// Cloned volumes in the daemon (rfc GHA-032): a cloneVol is a scaler
// RunnerVolume for one volume with source.clone, of any name and
// mountPath. Prepare gives a runner a clone of the active base, mounted at
// mountPath with the volume's flags; Finished offers a finished runner to
// the pool (promotion if its job matches the rules); Release deletes the
// clone. The gate holds new runners back while the volume's storage is
// below its free-space reserve. Nothing here knows what the volume holds.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/clonevol"
	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/scaler"
)

// cloneVol is one profile's cloned volume (scaler.RunnerVolume, Refresher,
// Gate). Volumes and profiles with the same uri share the clonePool.
type cloneVol struct {
	*clonePool
	name  string // the volume's name
	mount string // its mountPath in the runner
	flags runtime.Flags
	st    runtime.Stager
	// refs: the profile's CI pool, for rules on refs (nil: lookups fail,
	// so such rules never promote).
	refs ci.RefFacts
	// onSkip counts a refusal for unknown facts (metrics).
	onSkip func(reason string)
	log    *slog.Logger
}

var (
	_ scaler.RunnerVolume = (*cloneVol)(nil)
	_ scaler.Refresher    = (*cloneVol)(nil)
	_ scaler.Gate         = (*cloneVol)(nil)
	_ scaler.Lister       = (*cloneVol)(nil)
)

// Runners: the runners with a clone in this volume's pool (after a crash,
// the scaler releases the ones it doesn't know; Release also removes a
// staging bind left behind).
func (c *cloneVol) Runners() ([]string, error) { return c.pool.Runners() }

// Name of the volume (scaler.RunnerVolume).
func (c *cloneVol) Name() string { return c.name }

// stageKey: the runner's staging bind of this volume.
func (c *cloneVol) stageKey(runner string) string { return "clone-" + c.name + "-" + runner }

// Prepare: the runner's clone of the active base, mounted at mountPath
// with the volume's flags (through a staging bind when it has any, like
// every other volume).
func (c *cloneVol) Prepare(name string) (runtime.VolumeMount, error) {
	dir, err := c.pool.Clone(context.Background(), name)
	if err != nil {
		return runtime.VolumeMount{}, err
	}
	src := dir
	if c.flags.NoExec || c.flags.NoSuid || c.flags.NoDev {
		if src, err = c.st.Stage(c.stageKey(name), dir, c.flags); err != nil {
			_ = c.pool.Release(name)
			return runtime.VolumeMount{}, err
		}
	}
	return runtime.VolumeMount{Source: src, Target: c.mount, ReadOnly: c.flags.ReadOnly}, nil
}

// Release deletes the runner's staging bind and clone.
func (c *cloneVol) Release(name string) error {
	if u, ok := c.st.(runtime.Unstager); ok {
		if err := u.Unstage(c.stageKey(name)); err != nil {
			c.log.Warn("remove the clone's staging mount", "runner", name, "err", err)
		}
	}
	return c.pool.Release(name)
}

// Open is the gate: closed while a layer of the volume's storage is below
// its reserve; the profile's jobs then stay queued.
func (c *cloneVol) Open() (bool, string) {
	if short, _ := c.space.Short(); short {
		return false, "space"
	}
	return true, ""
}

// Finished promotes the finished runner's clone when its job matches.
func (c *cloneVol) Finished(ctx context.Context, name string, j scaler.JobInfo) {
	f := clonevol.Facts{Repo: j.Repo, Workflow: j.Workflow, Event: j.Event, Result: j.Result, RefLookup: c.refLookup(j)}
	if ok, why := c.pool.Eligible(ctx, f); !ok {
		c.log.Debug("clone not promoted", "runner", name, "reason", why, "repo", j.Repo, "workflow", j.Workflow, "event", j.Event, "result", j.Result)
		if why == "ref_lookup" && c.onSkip != nil { // unknown facts: count it (a "rule" miss is the normal case)
			c.onSkip(why)
		}
		return
	}
	start := time.Now()
	res, err := c.pool.Promote(ctx, name)
	switch {
	case err != nil && res == "skipped":
		c.log.Warn("clone not promoted", "runner", name, "err", err)
	case err != nil:
		c.log.Error("clone promotion failed", "runner", name, "err", err, "state", cloneState(c.pool.ClonePath(name)))
	case res == "promoted":
		c.log.Info("clone staged as the next base", "runner", name, "repo", j.Repo, "workflow", j.Workflow,
			"took", time.Since(start).Round(time.Millisecond))
	default:
		c.log.Warn("clone not promoted", "runner", name, "result", res)
	}
}

// refLookup reads the job's run ref from the CI system (rfc GHA-032).
func (c *cloneVol) refLookup(j scaler.JobInfo) func(context.Context) (string, bool, bool, error) {
	return func(ctx context.Context) (string, bool, bool, error) {
		if c.refs == nil {
			return "", false, false, errors.New("the CI driver can't report run refs")
		}
		owner, repo, _ := strings.Cut(j.Repo, "/")
		rr, err := c.refs.RunRef(ctx, owner, repo, j.WorkflowRunID)
		if err != nil {
			c.log.Warn("run ref lookup failed: clone not promoted (rules on refs never match unknown facts)",
				"repo", j.Repo, "run", j.WorkflowRunID, "err", err)
		}
		return rr.Ref, rr.Protected, rr.Fork, err
	}
}
