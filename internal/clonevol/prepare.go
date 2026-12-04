package clonevol

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Step is one prepare step: it changes the stage copy of a finished clone
// (root) before it may become the base. It never sees the runner's clone.
type Step interface {
	Apply(root string) error
}

// StepSpec is a step's config, already validated by the config package.
type StepSpec struct {
	Type   string
	Paths  []string // anchored patterns relative to the volume ("" in files = none)
	UID    int
	GID    int
	Delete []string // files: patterns to remove
}

// StepInfo describes a registered step type for validation, help and the
// schema.
type StepInfo struct {
	Name    string
	Summary string
	// Fields: the StepSpec fields this type uses (others must be unset).
	Fields []string
	// Validate checks a spec of this type (nil: no extra checks).
	Validate func(StepSpec) []error
}

// StepFactory builds a step from a validated spec.
type StepFactory func(StepSpec) (Step, error)

type stepEntry struct {
	info StepInfo
	new  StepFactory
}

var (
	stepMu  sync.RWMutex
	stepReg = map[string]stepEntry{}
)

// RegisterStep adds a prepare step type; called from init.
func RegisterStep(info StepInfo, f StepFactory) {
	stepMu.Lock()
	defer stepMu.Unlock()
	if _, dup := stepReg[info.Name]; dup {
		panic("clonevol: duplicate prepare step " + info.Name)
	}
	stepReg[info.Name] = stepEntry{info: info, new: f}
}

// LookupStep returns a registered step type's info.
func LookupStep(name string) (StepInfo, bool) {
	stepMu.RLock()
	defer stepMu.RUnlock()
	e, ok := stepReg[name]
	return e.info, ok
}

// StepNames lists the registered step types, sorted.
func StepNames() []string {
	stepMu.RLock()
	defer stepMu.RUnlock()
	out := make([]string, 0, len(stepReg))
	for n := range stepReg {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// NewStep builds the step for spec.
func NewStep(spec StepSpec) (Step, error) {
	stepMu.RLock()
	e, ok := stepReg[spec.Type]
	stepMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("prepare step %q is not available (have: %s)", spec.Type, strings.Join(StepNames(), ", "))
	}
	return e.new(spec)
}

// Anchored compiles patterns as ^(?:p)$.
func Anchored(ps []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(ps))
	for _, p := range ps {
		re, err := regexp.Compile("^(?:" + p + ")$")
		if err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// filesStep removes everything whose relative path matches.
type filesStep struct{ del []*regexp.Regexp }

func (s filesStep) Apply(root string) error { return deletePaths(root, s.del) }

// ownerStep gives matching paths (all when none are set) one owner, without
// following symlinks, so any later job can rewrite the base: a container
// job runs as root and leaves root-owned files behind.
type ownerStep struct {
	uid, gid int
	only     []*regexp.Regexp
}

func (s ownerStep) Apply(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if len(s.only) > 0 && path != root {
			rel, _ := filepath.Rel(root, path)
			if !matchesAny(s.only, rel) {
				return nil
			}
		}
		if !d.Type().IsRegular() && !d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			return nil // devices, sockets, fifos: left alone
		}
		return lchown(path, s.uid, s.gid)
	})
}

// lchown is os.Lchown (a test seam: chown to other ids needs root).
var lchown = os.Lchown

func matchesAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func validateOwner(s StepSpec) []error {
	var errs []error
	if s.UID < 0 || s.GID < 0 {
		errs = append(errs, fmt.Errorf("uid and gid: numeric ids >= 0 (got %d:%d)", s.UID, s.GID))
	}
	if _, err := Anchored(s.Paths); err != nil {
		errs = append(errs, fmt.Errorf("paths: %w", err))
	}
	return errs
}

func validateFiles(s StepSpec) []error {
	if len(s.Delete) == 0 {
		return []error{fmt.Errorf("delete: at least one path pattern")}
	}
	if _, err := Anchored(s.Delete); err != nil {
		return []error{fmt.Errorf("delete: %w", err)}
	}
	return nil
}

func init() {
	RegisterStep(StepInfo{Name: "files", Fields: []string{"delete"}, Validate: validateFiles,
		Summary: "delete paths matching the `delete` patterns (relative to the volume)"},
		func(s StepSpec) (Step, error) {
			res, err := Anchored(s.Delete)
			return filesStep{res}, err
		})
	RegisterStep(StepInfo{Name: "owner", Fields: []string{"uid", "gid", "paths"}, Validate: validateOwner,
		Summary: "chown (no symlink following) to uid:gid, all paths or those matching `paths`: no root-owned leftovers of a container job in the base"},
		func(s StepSpec) (Step, error) {
			res, err := Anchored(s.Paths)
			return ownerStep{uid: s.UID, gid: s.GID, only: res}, err
		})
}
