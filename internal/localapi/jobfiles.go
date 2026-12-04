package localapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"imece/internal/gitx"
	"imece/internal/identity"
	"imece/internal/node"
	"imece/internal/proto"
)

// job finds a job this node took.
func (s *Server) job(owner identity.PublicKey, task string) (node.Job, error) {
	js, err := s.node.Jobs()
	if err != nil {
		return node.Job{}, err
	}
	for _, j := range js {
		if j.Owner == owner && j.Grant.Task.ID == task {
			return j, nil
		}
	}
	return node.Job{}, node.ErrNoJob
}

// inputs downloads a job's inputs and, when the task carries a repository,
// clones it into <work dir>/repo once; asking again returns the same clone
// with the worker's changes in it.
func (s *Server) inputs(ctx context.Context, r *http.Request, _ empty) (InputsResponse, error) {
	owner, task, err := held(r)
	if err != nil {
		return InputsResponse{}, err
	}
	dir, err := s.node.FetchInputs(ctx, owner, task)
	if err != nil {
		return InputsResponse{}, err
	}
	resp := InputsResponse{InputsDir: dir, WorkDir: s.node.WorkDir(owner, task)}
	j, err := s.job(owner, task)
	if err != nil {
		return resp, err
	}
	hasBundle := false
	for _, in := range j.Grant.Task.Inputs {
		hasBundle = hasBundle || in.Name == RepoBundle
	}
	if !hasBundle {
		rt := remoteInfo(j.Grant.Task.Body)
		if rt.URL == "" {
			return resp, nil
		}
		repo := filepath.Join(resp.WorkDir, "repo")
		// A new clone takes the build output and caches of the last one.
		// The node logs a failure as an event: the clone is good without them.
		carry := func() { _, _ = s.node.CarryIgnored(owner, task, repo, rt.URL) }
		if err := s.cloneRemote(ctx, rt, j.Grant.Task.Scope != proto.ScopeFull, repo, carry); err != nil {
			return resp, err
		}
		if rt.Tip {
			// The clone pinned the base: the head of the branch when it was made.
			if rt.Base, err = gitx.Head(repo, gitx.BaseRef); err != nil {
				return resp, fmt.Errorf("the clone of %s names no base commit: %w", rt.URL, err)
			}
		}
		resp.RepoDir, resp.Base = repo, rt.Base
		resp.Remote, resp.Branch, resp.BaseBranch = rt.URL, rt.Branch, rt.BaseBranch
		return resp, nil
	}
	repo := filepath.Join(resp.WorkDir, "repo")
	if _, err := os.Stat(repo); errors.Is(err, fs.ErrNotExist) {
		if err := gitx.Unpack(filepath.Join(dir, RepoBundle), repo); err != nil {
			return resp, badRequest{err}
		}
	}
	resp.RepoDir, resp.Base = repo, baseOf(j.Grant.Task.Body)
	return resp, nil
}

// commit records the changes in a running job's clone as one commit, for a
// worker whose agent has no shell. Only the clone imece made for the job is
// committed to; the agent names no directory.
func (s *Server) commit(_ context.Context, r *http.Request, in CommitRequest) (CommitResponse, error) {
	owner, task, err := held(r)
	if err != nil {
		return CommitResponse{}, err
	}
	j, err := s.job(owner, task)
	if err != nil {
		return CommitResponse{}, err
	}
	if j.Status != node.JobRunning {
		return CommitResponse{}, node.ErrNoJob
	}
	repo := filepath.Join(s.node.WorkDir(owner, task), "repo")
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return CommitResponse{}, badRequest{errors.New("this job has no repository clone: the task carries none, or its inputs were not fetched yet")}
	}
	commit := gitx.Commit
	if in.Tracked {
		commit = gitx.CommitTracked
	}
	c, err := commit(repo, in.Message)
	if in.Tracked && errors.Is(err, gitx.ErrNothingToCommit) {
		// The new files the agent left still matter to the caller.
		return CommitResponse{Left: c.Left}, nil
	}
	if err != nil {
		return CommitResponse{}, badRequest{err}
	}
	return CommitResponse{Commit: c.Commit, Files: c.Files, Left: c.Left}, nil
}

// ErrStillCloning is returned while a remote repository is being cloned for a
// job; asking again later gives the clone.
var ErrStillCloning = errors.New("the repository is still being cloned; call again in a minute")

// CloneTimeout bounds a clone of a remote repository; cloneWait is how long
// one request waits for it before it answers ErrStillCloning.
var (
	CloneTimeout = 30 * time.Minute
	cloneWait    = 40 * time.Second
)

type cloneJob struct {
	done chan struct{}
	err  error
}

// cloneRemote clones the remote of rt at its base commit into dest once and
// then calls after (when not nil). The clone runs on its own
// (a client that gives up on a request does not stop it), and a failed one is
// tried again on the next request.
func (s *Server) cloneRemote(ctx context.Context, rt remoteTask, shallow bool, dest string, after func()) error {
	if _, err := os.Stat(dest); err == nil {
		return nil
	}
	s.clonesMu.Lock()
	job := s.clones[dest]
	if job == nil {
		if s.clones == nil {
			s.clones = map[string]*cloneJob{}
		}
		job = &cloneJob{done: make(chan struct{})}
		s.clones[dest] = job
		go func() {
			cctx, cancel := context.WithTimeout(context.Background(), CloneTimeout)
			defer cancel()
			go func() {
				select {
				case <-s.quit:
					cancel()
				case <-cctx.Done():
				}
			}()
			err := os.MkdirAll(filepath.Dir(dest), 0o700)
			if err == nil {
				from := rt.Base
				if rt.Tip {
					from = gitx.BranchHead(rt.BaseBranch)
				}
				err = gitx.CloneRemote(cctx, rt.URL, from, shallow, dest, rt.Branch)
			}
			if err == nil && after != nil {
				after()
			}
			s.clonesMu.Lock()
			job.err = err
			delete(s.clones, dest)
			s.clonesMu.Unlock()
			close(job.done)
		}()
	}
	s.clonesMu.Unlock()
	select {
	case <-job.done:
		if job.err != nil {
			return badRequest{fmt.Errorf("cloning %s: %w", rt.URL, job.err)}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(cloneWait):
		return ErrStillCloning
	}
}

// submit uploads the files and the bundle of the worker's repository, lists
// them among the outputs and submits.
func (s *Server) submit(ctx context.Context, r *http.Request, in SubmitRequest) (JobResponse, error) {
	owner, task, err := held(r)
	if err != nil {
		return JobResponse{}, err
	}
	paths := map[string]string{}
	for _, f := range in.Files {
		if err := absolute(f.Path); err != nil {
			return JobResponse{}, err
		}
		name := firstNonEmpty(f.Name, filepath.Base(f.Path))
		if _, dup := paths[name]; dup {
			return JobResponse{}, badRequest{fmt.Errorf("two files are named %q", name)}
		}
		paths[name] = f.Path
	}
	if in.Repo != nil {
		tmp, err := os.MkdirTemp("", "imece-submit-*")
		if err != nil {
			return JobResponse{}, err
		}
		defer os.RemoveAll(tmp)
		out, err := s.bundleResult(owner, task, *in.Repo, tmp)
		if err != nil {
			return JobResponse{}, err
		}
		if _, dup := paths[ResultBundle]; dup {
			return JobResponse{}, badRequest{fmt.Errorf("a file is already named %s", ResultBundle)}
		}
		paths[ResultBundle] = out
	}
	res := in.Result
	if len(paths) > 0 {
		refs, err := s.node.PushOutputs(ctx, owner, task, paths)
		if err != nil {
			return JobResponse{}, err
		}
		res.Outputs = append(res.Outputs, refs...)
	}
	job, err := s.node.Submit(ctx, owner, task, res)
	return JobResponse{Job: job}, err
}

// bundleResult writes the commits of the worker's repository since the base
// into tmp and returns the file.
func (s *Server) bundleResult(owner identity.PublicKey, task string, repo WorkRepo, tmp string) (string, error) {
	if err := absolute(repo.Dir); err != nil {
		return "", err
	}
	base := repo.Base
	if base == "" {
		j, err := s.job(owner, task)
		if err != nil {
			return "", err
		}
		if base = baseOf(j.Grant.Task.Body); base == "" && tipOf(j.Grant.Task.Body) {
			// A tip task: the clone recorded the commit it started from.
			base, _ = gitx.Head(repo.Dir, gitx.BaseRef)
		}
		if base == "" {
			return "", badRequest{errors.New("the task names no base commit: pass the base of the repository")}
		}
	}
	out := filepath.Join(tmp, ResultBundle)
	if err := gitx.Result(repo.Dir, base, out); err != nil {
		return "", badRequest{err}
	}
	return out, nil
}
