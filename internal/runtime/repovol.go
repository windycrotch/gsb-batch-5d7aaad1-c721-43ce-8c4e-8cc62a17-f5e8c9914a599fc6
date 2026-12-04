package runtime

// Job volumes: directories chosen per job ("repo": <owner>/<repo>, "workflow":
// <owner>/<repo>/<workflow file>). The job is only known when GitHub assigns
// it, after the runner container is already running. So every runner gets an
// empty per-runner "slot" directory per job volume at start, bind-mounted with
// rslave propagation, and on JobStarted the host bind-mounts the chosen
// directory onto the slot. The new mount propagates into the container. It is
// ID-mapped into the container's user namespace (as Sysbox does for regular
// bind mounts), so host uid 1001 shows up as uid 1001 inside. Verified on
// kernel 6.8 + Sysbox 0.7.1 (2026-10-30).
//
// Host layout under a volume's base directory:
//   <base>/<key parts...>/      persistent data (created on demand, 1001:1001 0750)
//   <base>/.slots/<runner>/     per-runner mount slot (removed with the runner)
//
// The slot root (<base>/.slots) is made a shared mount once, so mounts below it
// propagate into containers.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// RunnerUID/GID own volume directories (the "runner" user in the image).
const RunnerUID, RunnerGID = 1001, 1001

const slotsDir = ".slots"

var keyPartRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// KeyDir returns base/<parts...> (lower-cased), rejecting any component that
// could escape base or collide with the slot tree.
func KeyDir(base string, parts ...string) (string, error) {
	if len(parts) == 0 {
		return "", errors.New("empty volume key")
	}
	clean := make([]string, len(parts))
	for i, p := range parts {
		if !keyPartRE.MatchString(p) || p == "." || p == ".." || strings.HasPrefix(p, ".") {
			return "", fmt.Errorf("refusing volume path component %q", p)
		}
		clean[i] = strings.ToLower(p)
	}
	return filepath.Join(append([]string{base}, clean...)...), nil
}

// RepoDir returns the repo-volume directory for owner/repo under base.
func RepoDir(base, owner, repo string) (string, error) { return KeyDir(base, owner, repo) }

// WorkflowKey derives the workflow-volume key from a job: the job's own
// repository plus the workflow file name (without .yml/.yaml). It is keyed by
// the RUNNING repository, so a reusable workflow called from several repos gets
// one directory per calling repo, never a shared one.
//
// jobWorkflowRef looks like "owner/repo/.github/workflows/ci.yml@refs/heads/main"
// (for reusable workflows: the called workflow's ref, possibly in another repo).
func WorkflowKey(owner, repo, jobWorkflowRef string) ([]string, error) {
	path, _, _ := strings.Cut(jobWorkflowRef, "@")
	i := strings.Index(path, "/.github/workflows/")
	if i < 0 {
		return nil, fmt.Errorf("unrecognized jobWorkflowRef %q", jobWorkflowRef)
	}
	file := path[i+len("/.github/workflows/"):]
	if file == "" || strings.Contains(file, "/") {
		return nil, fmt.Errorf("unrecognized workflow file in %q", jobWorkflowRef)
	}
	name := strings.TrimSuffix(strings.TrimSuffix(file, ".yml"), ".yaml")
	if name == "" {
		return nil, fmt.Errorf("empty workflow name in %q", jobWorkflowRef)
	}
	return []string{owner, repo, name}, nil
}

// SlotDir is the per-runner mount slot of a volume.
func SlotDir(base, runner string) string { return filepath.Join(base, slotsDir, runner) }

// Mounter performs the host-side mount operations (fake in tests).
type Mounter interface {
	// EnsureShared makes dir a shared mount point (idempotent).
	EnsureShared(dir string) error
	// AttachIDMapped bind-mounts src onto dst, ID-mapped into the user namespace
	// of process pid (the container's init), always nosuid+nodev, plus ro/noexec.
	AttachIDMapped(src, dst string, pid int, readOnly, noExec bool) error
	// Detach unmounts everything mounted on dst (no error if nothing is).
	Detach(dst string) error
}

// JobVolume manages slots and attachments for one per-job volume kind.
type JobVolume struct {
	Kind     string // "repo" | "workflow" (logs, env names)
	Base     string // host base directory
	Mount    string // mount point inside runners
	ReadOnly bool   // mode without w
	NoExec   bool   // mode without x
	M        Mounter
}

// PrepareSlot creates the runner's empty slot (mounted into the container at
// start) and makes sure the slot tree propagates mounts.
func (v *JobVolume) PrepareSlot(runner string) (string, error) {
	root := filepath.Join(v.Base, slotsDir)
	if err := os.MkdirAll(root, 0o711); err != nil {
		return "", err
	}
	if err := v.M.EnsureShared(root); err != nil {
		return "", fmt.Errorf("make %s a shared mount: %w", root, err)
	}
	slot := SlotDir(v.Base, runner)
	if err := os.Mkdir(slot, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	_ = os.Chown(slot, RunnerUID, RunnerGID)
	return slot, nil
}

// Attach mounts base/<key...> into the runner's slot, creating it on demand.
func (v *JobVolume) Attach(runner string, key []string, pid int) (string, error) {
	dir, err := KeyDir(v.Base, key...)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	// chown only the key directories (never base itself or anything above it).
	for d := dir; d != filepath.Clean(v.Base) && strings.HasPrefix(d, filepath.Clean(v.Base)+"/"); d = filepath.Dir(d) {
		_ = os.Chown(d, RunnerUID, RunnerGID)
	}
	if err := v.M.AttachIDMapped(dir, SlotDir(v.Base, runner), pid, v.ReadOnly, v.NoExec); err != nil {
		return "", fmt.Errorf("attach %s: %w", dir, err)
	}
	return dir, nil
}

// Release detaches and removes the runner's slot. Safe to call repeatedly.
func (v *JobVolume) Release(runner string) error {
	slot := SlotDir(v.Base, runner)
	if err := v.M.Detach(slot); err != nil {
		return err
	}
	if err := os.Remove(slot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Slots lists runner names that currently have a slot (for stale cleanup).
func (v *JobVolume) Slots() ([]string, error) {
	es, err := os.ReadDir(filepath.Join(v.Base, slotsDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
