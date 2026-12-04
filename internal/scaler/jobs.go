// Job lifecycle: job events from the CI pool, job labels, prep timelines and per-job volumes.
package scaler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/metrics"
	"github.com/bigbadbyte/runbox/internal/runtime"
)

// runOf: exemplar labels of a job (rfc GHA-013).
func runOf(j ci.RunnerJob) metrics.Run {
	return metrics.Run{WorkflowRunID: j.Job.RunID, Runner: j.Runner, Event: j.Job.Event}
}

func (s *Scaler) recordJobStarted(j ci.RunnerJob) {
	if s.o.Metrics == nil {
		return
	}
	var startup, queued time.Duration
	s.mu.Lock()
	if r, ok := s.runners[j.Runner]; ok && !r.busy {
		startup = s.o.Now().Sub(r.started)
	}
	s.mu.Unlock()
	if q, a := j.Job.QueuedAt, j.Job.AssignedAt; !q.IsZero() && !a.IsZero() && a.After(q) {
		queued = a.Sub(q)
	}
	s.o.Metrics.JobStarted(startup, queued, runOf(j))
}

func (s *Scaler) recordJobCompleted(j ci.RunnerJob) {
	if s.o.Metrics == nil {
		return
	}
	var d time.Duration
	s.mu.Lock()
	if r, ok := s.runners[j.Runner]; ok && r.busy && !r.busySince.IsZero() {
		d = s.o.Now().Sub(r.busySince)
	}
	s.mu.Unlock()
	s.o.Metrics.JobCompleted(j.Result, d, runOf(j))
}

func (s *Scaler) markBusy(name, job, repo, workflowRef string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[name]; ok {
		r.busy = true
		r.busySince = s.o.Now()
		s.log.Info("job started", "runner", name, "job", job, "repo", repo, "workflowRef", workflowRef)
	}
}

func (s *Scaler) setJob(j ci.RunnerJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[j.Runner]; ok {
		r.job = JobInfo{Repo: j.Job.Owner + "/" + j.Job.Repository, Workflow: workflowFile(j.Job.WorkflowRef), Job: j.Job.Name, RunID: j.Job.ID,
			WorkflowRunID: j.Job.RunID, Event: j.Job.Event, Backend: r.h.Backend}
		s.o.Jobs.put(j.Runner, r.job)
	}
}

// setResult records a completed job's result (refresh rules, rfc GHA-032).
func (s *Scaler) setResult(name, result string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runners[name]; ok {
		r.job.Result = result
		s.o.Jobs.put(name, r.job)
	}
	if ch, ok := s.results[name]; ok { // already gone, its disk waits (awaitResult)
		select {
		case ch <- result:
		default:
		}
	}
}

// workflowFile extracts "ci.yml" from "owner/repo/.github/workflows/ci.yml@refs/heads/main".
func workflowFile(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// notePrep marks the job as started and, shortly after (the job-started hook
// runs once the runner has fetched the job), reads the container's phases
// and reports the full prep timeline once per runner.
func (s *Scaler) notePrep(j ci.RunnerJob) {
	name := j.Runner
	s.mu.Lock()
	r, ok := s.runners[name]
	if !ok || !r.phases.JobStarted.IsZero() {
		s.mu.Unlock()
		return
	}
	r.phases.JobStarted = s.o.Now()
	r.phases.Queued, r.phases.PoolAssigned, r.phases.RunnerAssigned = j.Job.QueuedAt, j.Job.PoolAssignedAt, j.Job.AssignedAt
	h := r.h
	s.mu.Unlock()
	delay := s.o.PrepReadDelay
	if delay == 0 {
		delay = 20 * time.Second
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// poll until the hook marked job_ready (or give up after ~delay)
		deadline := time.Now().Add(delay)
		var ph Phases
		for {
			s.mu.Lock()
			r, ok := s.runners[name]
			if ok {
				ph = r.phases
			}
			s.mu.Unlock()
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(s.bg, 5*time.Second)
			b, err := s.readPhases(ctx, h)
			cancel()
			if err == nil {
				ParseContainerPhases(strings.NewReader(string(b)), &ph)
			}
			if !ph.JobReady.IsZero() || time.Now().After(deadline) {
				break
			}
			select {
			case <-s.bg.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		d, total := ph.Durations()
		s.o.Metrics.Prep(d, total, runOf(j))
		s.log.Info("runner prep", "runner", name, "job", j.Job.Name, "phases", ph.Summary())
	}()
}

// jobKey returns the directory key of a per-job volume for a job.
func jobKey(kind string, j ci.Job) ([]string, error) {
	switch kind {
	case "repo":
		return []string{j.Owner, j.Repository}, nil
	case "workflow":
		return runtime.WorkflowKey(j.Owner, j.Repository, j.WorkflowRef)
	}
	return nil, fmt.Errorf("unknown job volume kind %q", kind)
}

// startAttach attaches the job's volumes in the background, off the locked
// event loop (rfc GHA-035: doing it inline made them wait behind the rest of
// the event and other jobs' container starts; the in-container hook waits for
// them), and records the "scheduled" latency: job reported started until the
// attach runs. done: kinds already attached on the job's claim (rfc GHA-038).
func (s *Scaler) startAttach(rj ci.RunnerJob, done []string) {
	if len(s.o.JobVolumes) == 0 {
		return
	}
	var kinds []string
	for _, v := range s.o.JobVolumes {
		if !slices.Contains(done, v.Kind) {
			kinds = append(kinds, v.Kind)
		}
	}
	if len(kinds) == 0 {
		return
	}
	started := s.o.Now()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if s.o.Metrics != nil {
			wait := s.o.Now().Sub(started)
			for _, v := range s.o.JobVolumes {
				s.o.Metrics.VolumeAttachTime(v.Kind, "scheduled", wait)
			}
		}
		s.attachKinds(s.bg, rj, kinds...)
	}()
}

// attachKinds mounts the given kinds of per-job volume into the runner that
// started the job. On failure the job still starts, but the in-image
// job-started hook fails it with a clear message instead of letting it write
// into an empty placeholder.
func (s *Scaler) attachKinds(ctx context.Context, rj ci.RunnerJob, kinds ...string) {
	j := struct {
		RunnerName     string
		JobWorkflowRef string
		job            ci.Job
	}{rj.Runner, rj.Job.WorkflowRef, rj.Job}
	if len(s.o.JobVolumes) == 0 {
		return
	}
	s.mu.Lock()
	r, ok := s.runners[j.RunnerName]
	s.mu.Unlock()
	if !ok {
		return
	}
	attach, err := s.volumeAttacher(ctx, r.h)
	for _, v := range s.o.JobVolumes {
		if !slices.Contains(kinds, v.Kind) {
			continue
		}
		if err != nil {
			s.log.Error(v.Kind+" volume NOT attached; the job will fail its volume check", "runner", j.RunnerName, "err", err)
			s.o.Metrics.VolumeAttach(v.Kind, false)
			continue
		}
		key, kerr := jobKey(v.Kind, j.job)
		if kerr != nil {
			s.log.Error(v.Kind+" volume NOT attached; the job will fail its volume check", "runner", j.RunnerName,
				"workflowRef", j.JobWorkflowRef, "err", kerr)
			s.o.Metrics.VolumeAttach(v.Kind, false)
			continue
		}
		mountStart := s.o.Now()
		dir, aerr := attach(v, j.RunnerName, key)
		s.o.Metrics.VolumeAttachTime(v.Kind, "mount", s.o.Now().Sub(mountStart))
		if aerr != nil {
			s.log.Error(v.Kind+" volume NOT attached; the job will fail its volume check", "runner", j.RunnerName,
				"key", strings.Join(key, "/"), "err", aerr)
			s.o.Metrics.VolumeAttach(v.Kind, false)
			continue
		}
		s.o.Metrics.VolumeAttach(v.Kind, true)
		s.log.Info(v.Kind+" volume attached", "runner", j.RunnerName, "key", strings.Join(key, "/"), "dir", dir)
	}
}

func (s *Scaler) releaseSlots(name string) {
	for _, v := range s.o.JobVolumes {
		if err := v.Release(name); err != nil {
			s.log.Warn("release "+v.Kind+" volume slot failed", "name", name, "err", err)
		}
	}
}

// CleanupStaleSlots releases volume slots of runners this scaler does not know
// (left by a crash). Only slots with this profile's name prefix are touched,
// since volume bases may be shared between profiles. Call after Adopt.
func (s *Scaler) CleanupStaleSlots() {
	s.cleanupStaleVolumes()
	for _, v := range s.o.JobVolumes {
		names, err := v.Slots()
		if err != nil {
			s.log.Warn("list "+v.Kind+" volume slots", "err", err)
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
				s.log.Info("released stale "+v.Kind+" volume slot", "runner", n)
			}
		}
	}
}

// volumeAttacher: the backend's per-job volume attach for one runner
// (rfc GHA-022). Config load rejects per-job volumes on backends without
// it, so missing it here is an error.
func (s *Scaler) volumeAttacher(ctx context.Context, h runtime.Handle) (func(*runtime.JobVolume, string, []string) (string, error), error) {
	va, ok := s.rt.(runtime.VolumeAttacher)
	if !ok {
		return nil, errors.New("runtime " + s.rt.Name() + " can't attach per-job volumes")
	}
	return va.Attacher(ctx, h)
}

// readFile reads a file from inside a runner, if the backend can.
// readPhases reads a runner's startup phases file: runtime.PhasesFile, else
// the file runner images up to 0.23.0 write (rfc RBX-001).
func (s *Scaler) readPhases(ctx context.Context, h runtime.Handle) ([]byte, error) {
	b, err := s.readFile(ctx, h, runtime.PhasesFile)
	if err != nil || len(b) == 0 {
		if old, oerr := s.readFile(ctx, h, runtime.LegacyPhasesFile); oerr == nil {
			return old, nil
		}
	}
	return b, err
}

func (s *Scaler) readFile(ctx context.Context, h runtime.Handle, path string) ([]byte, error) {
	fr, ok := s.rt.(runtime.FileReader)
	if !ok {
		return nil, errors.New("runtime " + s.rt.Name() + " can't read runner files")
	}
	return fr.ReadFile(ctx, h, path)
}
