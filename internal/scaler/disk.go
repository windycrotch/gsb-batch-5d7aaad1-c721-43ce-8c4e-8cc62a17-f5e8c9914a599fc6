package scaler

import (
	"context"
	"fmt"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// RunnerDisk provisions per-runner disk images (runner.resources.max.diskMB).
type RunnerDisk interface {
	Prepare(name string) (dockerDir, workDir string, err error)
	Release(name string) error
}

// RunnerVolume provisions one per-runner volume before its container
// starts (rfc GHA-032: a cloned volume). Prepare returns the mount the
// runner gets; Release runs after the container is confirmed gone.
type RunnerVolume interface {
	Name() string
	Prepare(name string) (runtime.VolumeMount, error)
	Release(name string) error
}

// Refresher, if a RunnerVolume implements it, is offered every finished
// runner after its container is confirmed gone and before Release (its
// data is quiescent): a cloned volume may promote it to the next base
// (rfc GHA-032).
type Refresher interface {
	Finished(ctx context.Context, name string, job JobInfo)
}

// Lister, if a RunnerVolume implements it, names the runners it holds
// something for (after a crash some may be gone: CleanupStaleSlots
// releases those of this profile's name prefix).
type Lister interface {
	Runners() ([]string, error)
}

// Gate, if a RunnerVolume implements it, can hold new runners back: while
// Open reports false (e.g. its storage is low on space) the profile starts
// no runner and its jobs stay queued (queue_length reason = the returned
// reason).
type Gate interface {
	Open() (ok bool, reason string)
}

// prepareVolumes prepares every per-runner volume and adds its mount to
// spec (after the template's start volumes); each one's Release is in undo.
func (s *Scaler) prepareVolumes(name string, spec *runtime.RunnerSpec, undo *rollback) error {
	mounts := append([]runtime.VolumeMount(nil), spec.Mounts...)
	for _, v := range s.o.Volumes {
		m, err := v.Prepare(name)
		if err != nil {
			return fmt.Errorf("prepare volume %s: %w", v.Name(), err)
		}
		v := v
		undo.add(func() {
			if err := v.Release(name); err != nil {
				s.log.Warn("release runner volume", "name", name, "volume", v.Name(), "err", err)
			}
		})
		mounts = append(mounts, m)
	}
	spec.Mounts = mounts
	return nil
}

// volumesOpen: every gated volume accepts a new runner.
func (s *Scaler) volumesOpen() (bool, string) {
	for _, v := range s.o.Volumes {
		if g, ok := v.(Gate); ok {
			if open, reason := g.Open(); !open {
				return false, reason
			}
		}
	}
	return true, ""
}

// releaseVolumes releases a gone runner's volumes; keep (when set) is left
// for a refresh that waits for the job's result (awaitResult).
func (s *Scaler) releaseVolumes(name string, keep map[string]bool) {
	for _, v := range s.o.Volumes {
		if keep[v.Name()] {
			continue
		}
		if err := v.Release(name); err != nil {
			s.log.Warn("release runner volume", "name", name, "volume", v.Name(), "err", err)
		}
	}
}

// refreshers: the volumes that may refresh from a finished runner.
func (s *Scaler) refreshers() []RunnerVolume {
	var out []RunnerVolume
	for _, v := range s.o.Volumes {
		if _, ok := v.(Refresher); ok {
			out = append(out, v)
		}
	}
	return out
}

// cleanupStaleVolumes releases per-runner volumes (clones) of runners this
// scaler doesn't know, with this profile's name prefix (pools may be
// shared between profiles).
func (s *Scaler) cleanupStaleVolumes() {
	for _, v := range s.o.Volumes {
		l, ok := v.(Lister)
		if !ok {
			continue
		}
		names, err := l.Runners()
		if err != nil {
			s.log.Warn("list volume "+v.Name()+" runners", "err", err)
			continue
		}
		for _, n := range names {
			if !s.ownName(n) {
				continue
			}
			s.mu.Lock()
			_, live := s.runners[n]
			s.mu.Unlock()
			if !live {
				_ = v.Release(n)
				s.log.Info("released stale volume "+v.Name(), "runner", n)
			}
		}
	}
}

// ident is what a runner is (beyond its name and container): the image it
// runs and whether it reported its start.
type ident struct {
	image  runtime.ImageInfo
	booted bool // the image reported runner_start (start timeout off); adopted runners count as booted
}

// imageInfo asks the backend which image a runner runs (logs, metrics);
// unknown (no ability, error) is empty, never a failure.
func (s *Scaler) imageInfo(ctx context.Context, h runtime.Handle) runtime.ImageInfo {
	ii, ok := s.rt.(runtime.ImageInspector)
	if !ok {
		return runtime.ImageInfo{}
	}
	info, err := ii.ImageInfo(ctx, h)
	if err != nil {
		s.log.Debug("runner image info", "container", short(h.ID), "err", err)
	}
	return info
}
