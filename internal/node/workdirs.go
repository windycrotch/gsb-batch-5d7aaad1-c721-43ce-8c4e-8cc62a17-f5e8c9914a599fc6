package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"imece/internal/gitx"
	"imece/internal/identity"
	"imece/internal/store"
)

// Work folders: a job's inputs and its clone of the repository live in
// WorkDir until nothing can use them again. A clone can be large: what the
// build tools make in it (output, caches, downloaded packages: the files git
// ignores) is often many times the size of the code. So the node removes the
// folders, and it moves those files from one clone of a repository to the
// next, which then need not make them again.
const (
	// WorkKeep is how long the folder of a job that could come back to this
	// node (rejected, released, blocked) is kept after the job last changed.
	// Taken again, the job goes on in the same clone.
	WorkKeep = 7 * 24 * time.Hour
	// SeedKeep is how long the ignored files of a repository wait for its
	// next clone.
	SeedKeep = 30 * 24 * time.Hour
	// workSweepEvery is how often the node looks for folders to remove.
	workSweepEvery = 10 * time.Minute
	// trashPrefix marks a folder taken out of use and not yet removed.
	trashPrefix = ".trash-"
	// seedsDir holds, for each owner and repository, the last clone that
	// ended with ignored files in it, until the next clone takes them.
	seedsDir = ".seeds"
)

// workKept says if the folder of a job with this status is still of use at
// age (the time since the job last changed).
func workKept(status string, age time.Duration) bool {
	switch status {
	case JobRunning, JobOutbox, JobDelivered:
		// Running, or waiting on the owner, who can reject the result: the
		// next attempt goes on in the same clone.
		return true
	case JobRejected, JobReleased, JobBlocked:
		return age < WorkKeep
	}
	// accepted, stale, lost, failed: no attempt of this node comes back
	// to the folder (a task given to this node again gets a new clone).
	return false
}

// seedKey names the seed of a repository: one per owner, so that the files
// of one owner's work never reach another owner's task.
func seedKey(owner identity.PublicKey, url string) string {
	sum := sha256.Sum256([]byte(string(owner) + "\n" + url))
	return hex.EncodeToString(sum[:12])
}

// CarryIgnored moves the files git ignores (build output, caches, downloaded
// packages) into repo, the new clone of url for a job, from the last clone of
// the same repository for the same owner: the seed a finished job left, or
// else the newest folder of a job of that owner that does not run. Only the
// paths git ignores in both clones move, and none replaces a file of the new
// clone. It returns the paths it moved.
func (n *Node) CarryIgnored(owner identity.PublicKey, taskID, repo, url string) (moved []string, err error) {
	defer func() {
		if err != nil {
			store.Event(n.db, n.now().Unix(), "carry-failed", taskID, string(owner), err.Error())
		}
	}()
	n.workMu.Lock()
	defer n.workMu.Unlock()
	root := filepath.Join(n.dir, "work")
	seed := filepath.Join(root, seedsDir, seedKey(owner, url))
	sources := []string{}
	if fi, err := os.Stat(seed); err == nil && fi.IsDir() {
		sources = append(sources, seed)
	}
	js, err := n.jobs(`owner=? AND task_id<>? AND status<>? ORDER BY updated_at DESC, seq DESC`, owner, taskID, JobRunning)
	if err != nil {
		return nil, err
	}
	for _, j := range js {
		dir := filepath.Join(n.WorkDir(j.Owner, j.Grant.Task.ID), "repo")
		if u, err := gitx.RemoteURL(dir); err == nil && u == url {
			sources = append(sources, dir)
		}
	}
	for _, src := range sources {
		paths, err := gitx.Ignored(src, repo)
		if err != nil || len(paths) == 0 {
			continue
		}
		moved := moveAll(src, repo, paths)
		if len(moved) > 0 {
			store.Event(n.db, n.now().Unix(), "carried", taskID, string(owner),
				strconv.Itoa(len(moved))+" ignored path(s) from the last clone of "+url)
		}
		if src == seed {
			// Spent: what is left is the code, which the new clone has.
			// The next sweep removes it.
			if _, err := n.trash(root, seed); err != nil {
				return moved, err
			}
		}
		return moved, nil
	}
	return nil, nil
}

// moveAll moves paths (relative, a folder ending in "/") from one clone to
// another. A path whose folder the new clone lacks, or that the new clone
// has, stays.
func moveAll(from, to string, paths []string) []string {
	moved := []string{}
	for _, p := range paths {
		rel := filepath.FromSlash(strings.TrimSuffix(p, "/"))
		if !filepath.IsLocal(rel) {
			continue
		}
		dst := filepath.Join(to, rel)
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		if fi, err := os.Stat(filepath.Dir(dst)); err != nil || !fi.IsDir() {
			continue
		}
		if os.Rename(filepath.Join(from, rel), dst) == nil {
			moved = append(moved, p)
		}
	}
	return moved
}

// trash renames dir to a trash name in root, out of the way of the jobs, and
// returns the new path ("" when dir is gone already). The caller holds
// workMu.
func (n *Node) trash(root, dir string) (string, error) {
	n.trashSeq++
	to := filepath.Join(root, trashPrefix+strconv.FormatInt(n.now().UnixNano(), 36)+"-"+strconv.Itoa(n.trashSeq)+"-"+filepath.Base(dir))
	if err := os.Rename(dir, to); err != nil {
		if errors.Is(err, fs.ErrNotExist) { // another sweep took it
			return "", nil
		}
		return "", err
	}
	return to, nil
}

// SweepWork removes the work folders no job can use again: those of finished
// jobs, those of jobs that ended more than WorkKeep ago and those of no job.
// Before a clone goes, its ignored files become the seed of its repository
// (when they are newer than the seed there). Seeds not taken for SeedKeep go.
// It returns how many folders it removed.
func (n *Node) SweepWork() (int, error) {
	root := filepath.Join(n.dir, "work")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	retired, err := n.retireWork(root, entries)
	errs := []error{err}
	removed := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), trashPrefix) {
			// Left by a sweep that could not finish, or a spent seed.
			errs = append(errs, os.RemoveAll(filepath.Join(root, e.Name())))
		}
	}
	for _, dir := range retired {
		// A file still open (Windows) stops it; the next sweep tries again.
		rerr := os.RemoveAll(dir)
		if rerr == nil {
			removed++
		}
		errs = append(errs, rerr)
	}
	return removed, errors.Join(errs...)
}

// retireWork moves the folders to remove out of the way, under workMu so that
// a job taken meanwhile cannot start in one of them, and returns where they
// went. It keeps the ignored files of their clones as seeds first.
func (n *Node) retireWork(root string, entries []os.DirEntry) ([]string, error) {
	n.workMu.Lock()
	defer n.workMu.Unlock()
	js, err := n.Jobs() // newest first: the newest clone of a repository is its seed
	if err != nil {
		return nil, err
	}
	now := n.now()
	present := map[string]bool{}
	for _, e := range entries {
		present[e.Name()] = true
	}
	var retired []string
	var errs []error
	retire := func(dir string) {
		to, err := n.trash(root, dir)
		if err != nil {
			errs = append(errs, err)
		} else if to != "" {
			retired = append(retired, to)
		}
	}
	seeded := map[string]bool{}
	for _, j := range js {
		dir := n.WorkDir(j.Owner, j.Grant.Task.ID)
		name := filepath.Base(dir)
		if !present[name] {
			continue
		}
		delete(present, name) // kept or retired here
		if workKept(j.Status, now.Sub(time.Unix(j.UpdatedAt, 0))) {
			continue
		}
		if err := n.keepSeed(root, filepath.Join(dir, "repo"), j, seeded); err != nil {
			errs = append(errs, err)
		}
		retire(dir)
	}
	for name := range present {
		switch {
		case strings.HasPrefix(name, trashPrefix):
		case name == seedsDir:
			errs = append(errs, n.expireSeeds(root, retire))
		default: // no job names it
			retire(filepath.Join(root, name))
		}
	}
	return retired, errors.Join(errs...)
}

// keepSeed makes the clone in repo, of a job that ended, the seed of its
// repository, if it holds ignored files and the seed there is older.
func (n *Node) keepSeed(root, repo string, j Job, seeded map[string]bool) error {
	url, err := gitx.RemoteURL(repo)
	if err != nil {
		return nil // no clone, or none of a remote
	}
	key := seedKey(j.Owner, url)
	if seeded[key] {
		return nil // a newer clone is the seed already
	}
	if paths, err := gitx.Ignored(repo, repo); err != nil || len(paths) == 0 {
		return nil
	}
	seed := filepath.Join(root, seedsDir, key)
	ended := time.Unix(j.UpdatedAt, 0)
	if fi, err := os.Stat(seed); err == nil {
		if !fi.ModTime().Before(ended) {
			return nil
		}
		if _, err := n.trash(root, seed); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(seed), 0o700); err != nil {
		return err
	}
	if err := os.Rename(repo, seed); err != nil {
		return err
	}
	seeded[key] = true
	return os.Chtimes(seed, ended, ended)
}

// expireSeeds retires the seeds that waited longer than SeedKeep.
func (n *Node) expireSeeds(root string, retire func(string)) error {
	dir := filepath.Join(root, seedsDir)
	seeds, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, s := range seeds {
		fi, err := s.Info()
		if err != nil {
			continue
		}
		if n.now().Sub(fi.ModTime()) >= SeedKeep {
			retire(filepath.Join(dir, s.Name()))
		}
	}
	return nil
}

// sweepWork is SweepWork for the background: it logs what it did.
func (n *Node) sweepWork() {
	removed, err := n.SweepWork()
	if removed > 0 {
		n.logf("removed %d work folder(s) no job uses", removed)
	}
	if err != nil {
		n.logf("work folders: %v", err)
	}
}
