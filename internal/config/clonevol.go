package config

// Cloned volumes (rfc GHA-032): any volume with source.clone gives every
// runner a writable copy-on-write clone of a shared base at its mountPath.
// Selected finished jobs refresh the base. Nothing here knows what the
// volume holds: mountPath /var/lib/docker simply makes it Docker's state.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bigbadbyte/runbox/internal/clonevol"
)

// VolumeSource is a volume's source: exactly one type (rfc GHA-032). Only
// clone exists; hostPath is the directory shorthand. A new type is one
// field here plus its validation.
type VolumeSource struct {
	Clone *CloneSource `yaml:"clone,omitempty"`
}

// CloneSource: each runner gets a writable clone of the active base.
type CloneSource struct {
	Backend string        `yaml:"backend,omitempty"`
	URI     string        `yaml:"uri,omitempty"`     // host dir holding the base slots
	MaxSize string        `yaml:"maxSize,omitempty"` // a base never exceeds this ("" = unlimited)
	Image   CloneImage    `yaml:"image,omitempty"`   // daemon-managed btrfs image at uri (no spare disk)
	Space   CloneSpace    `yaml:"space,omitempty"`   // free-space levels (defaults when empty)
	Refresh RefreshPolicy `yaml:"refresh,omitempty"`
}

// CloneSpace: free-space levels for every file system the volume can fill
// (the pool's; the host's under a sparse image). Each a size ("5GiB") or a
// percentage of that file system's size ("20%"); "" = default.
type CloneSpace struct {
	Warn    string `yaml:"warn,omitempty"`    // alarm; default 20%
	Reserve string `yaml:"reserve,omitempty"` // runners wait below it; default min(5GiB, 20%)
	Slack   string `yaml:"slack,omitempty"`   // never handed out; default 1GiB
}

// Policy parses the levels.
func (s CloneSpace) Policy() (clonevol.SpacePolicy, error) {
	var p clonevol.SpacePolicy
	var err error
	for _, f := range []struct {
		name, v string
		dst     *clonevol.Level
	}{{"warn", s.Warn, &p.Warn}, {"reserve", s.Reserve, &p.Reserve}, {"slack", s.Slack, &p.Slack}} {
		if *f.dst, err = clonevol.ParseLevel(f.v, ParseSize); err != nil {
			return p, fmt.Errorf("%s: %w", f.name, err)
		}
	}
	return p, nil
}

// CloneImage: the daemon creates a btrfs file system in an image file and
// loop-mounts it at uri (root phase, direct I/O, discard), for hosts
// without a spare disk. Off unless Size is set.
type CloneImage struct {
	File        string `yaml:"file,omitempty"` // default <uri>.img
	Size        string `yaml:"size,omitempty"` // file system size; "" = no image (uri must already be btrfs)
	Preallocate bool   `yaml:"preallocate,omitempty"`
}

// Managed: the daemon provides uri's file system from an image.
func (c *CloneSource) Managed() bool { return c != nil && c.Image.Size != "" }

// ImageFile: the image path (default <uri>.img).
func (c *CloneSource) ImageFile() string {
	if c.Image.File != "" {
		return filepath.Clean(c.Image.File)
	}
	return filepath.Clean(c.URI) + ".img"
}

// RefreshPolicy: which finished jobs may become the next base, and how often.
type RefreshPolicy struct {
	Interval Duration      `yaml:"interval,omitempty"`
	When     []RefreshRule `yaml:"when,omitempty"`
	Prepare  []PrepareStep `yaml:"prepare,omitempty"`
}

// RefreshRule: all set fields must match (rules are ORed). Facts come from
// the CI driver only (rfc GHA-023 §10.2). Patterns are anchored.
type RefreshRule struct {
	Repo      string   `yaml:"repo,omitempty"`
	Workflows []string `yaml:"workflows,omitempty"`
	Events    []string `yaml:"events,omitempty"`
	Result    string   `yaml:"result,omitempty"`
	// Refs and ProtectedRef come from the CI system's API at job end (one
	// lookup per finished job that the other fields already matched).
	Refs         []string `yaml:"refs,omitempty"`
	ProtectedRef *bool    `yaml:"protectedRef,omitempty"`
	// Fork: false = only runs whose head is in the same repository (a pull
	// request from a branch of the repo, not from a fork); true = only fork
	// runs. Read from the CI system's API at job end, like Refs.
	Fork *bool `yaml:"fork,omitempty"`
}

// PrepareStep: one step applied to a finished clone before it may become
// the base. Types are registered in clonevol (files, owner; see
// clonevol.StepNames); the type decides which fields apply.
type PrepareStep struct {
	Type   string   `yaml:"type,omitempty"`
	Delete []string `yaml:"delete,omitempty"` // files
	UID    *int     `yaml:"uid,omitempty"`    // owner
	GID    *int     `yaml:"gid,omitempty"`    // owner
	Paths  []string `yaml:"paths,omitempty"`  // owner: limit to these (anchored, relative); empty = all
}

// Spec converts the step for clonevol (unset ids are -1: rejected there).
func (p PrepareStep) Spec() clonevol.StepSpec {
	id := func(v *int) int {
		if v == nil {
			return -1
		}
		return *v
	}
	return clonevol.StepSpec{Type: p.Type, Delete: p.Delete, UID: id(p.UID), GID: id(p.GID), Paths: p.Paths}
}

// set lists the fields given in the config.
func (p PrepareStep) set() []string {
	var f []string
	for name, on := range map[string]bool{"delete": len(p.Delete) > 0, "uid": p.UID != nil, "gid": p.GID != nil, "paths": len(p.Paths) > 0} {
		if on {
			f = append(f, name)
		}
	}
	sort.Strings(f)
	return f
}

// DefaultRefreshInterval: new data becomes visible no sooner than this.
const DefaultRefreshInterval = 10 * time.Minute

// Clones returns the cloned volumes, sorted by name.
func (v VolumesConfig) Clones() []NamedVolume {
	var out []NamedVolume
	for n, x := range v {
		if x.Source.Clone != nil {
			out = append(out, NamedVolume{n, x})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (c *CloneSource) applyDefaults() {
	if c.Backend == "" {
		c.Backend = "btrfs"
	}
	if c.Refresh.Interval.Duration == 0 {
		c.Refresh.Interval.Duration = DefaultRefreshInterval
	}
	for i := range c.Refresh.Prepare {
		if c.Refresh.Prepare[i].Type == "" {
			c.Refresh.Prepare[i].Type = "files"
		}
	}
}

// validateClonedVolume: a cloned volume (any name except the predefined
// ones): its data comes from source.clone, so no hostPath; an explicit
// mountPath (any path, e.g. /var/lib/docker for Docker's state); sizes and
// rules valid.
func validateClonedVolume(n string, x Volume) []error {
	key := "volumes." + n
	var errs []error
	if _, ok := predefinedMount[n]; ok {
		errs = append(errs, fmt.Errorf("%s.source: predefined volumes are directories; use another name for a cloned volume", key))
	}
	if x.HostPath != "" {
		errs = append(errs, fmt.Errorf("%s: hostPath and source.clone are exclusive (use source.clone.uri)", key))
	}
	if !filepath.IsAbs(x.MountPath) {
		errs = append(errs, fmt.Errorf("%s.mountPath: an absolute path in the runner is required", key))
	}
	if _, err := ParseMode(x.Mode); err != nil {
		errs = append(errs, fmt.Errorf("%s.%w", key, err))
	}
	errs = append(errs, x.Source.Clone.validate(key+".source.clone")...)
	return append(errs, validateCloneSizes(key, x)...)
}

// maxSizeNeedsClone: maxSize limits a clone; a directory volume has none.
func maxSizeNeedsClone(key string, x Volume) []error {
	if x.MaxSize != "" {
		return []error{fmt.Errorf("%s.maxSize: only for a cloned volume (source.clone)", key)}
	}
	return nil
}

func (c *CloneSource) validate(key string) []error {
	var errs []error
	if _, ok := clonevol.Lookup(c.Backend); !ok {
		errs = append(errs, fmt.Errorf("%s.backend: %q is not one of %v", key, c.Backend, clonevol.Names()))
	}
	if !filepath.IsAbs(c.URI) {
		errs = append(errs, fmt.Errorf("%s.uri: an absolute host directory is required", key))
	} else if h := filepath.Clean(c.URI); IsUnsafeHostPath(h) || contains(forbiddenManagedHostPaths, h) {
		errs = append(errs, fmt.Errorf("%s.uri: %s is not allowed; use a dedicated directory", key, h))
	}
	errs = append(errs, c.validateImage(key)...)
	if _, err := c.Space.Policy(); err != nil {
		errs = append(errs, fmt.Errorf("%s.space.%w", key, err))
	}
	if c.Refresh.Interval.Duration < time.Minute {
		errs = append(errs, fmt.Errorf("%s.refresh.interval: at least 1m", key))
	}
	for i, r := range c.Refresh.When {
		errs = append(errs, r.validate(fmt.Sprintf("%s.refresh.when[%d]", key, i))...)
	}
	for i, p := range c.Refresh.Prepare {
		errs = append(errs, p.validate(fmt.Sprintf("%s.refresh.prepare[%d]", key, i))...)
	}
	return errs
}

// validateImage: a managed image is btrfs only, at least 1 GiB, outside uri.
func (c *CloneSource) validateImage(key string) []error {
	im := c.Image
	if im.Size == "" {
		if im.File != "" || im.Preallocate {
			return []error{fmt.Errorf("%s.image: file/preallocate need image.size", key)}
		}
		return nil
	}
	var errs []error
	sz, err := ParseSize(im.Size)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("%s.image.size: %w", key, err))
	case sz < 1<<30:
		errs = append(errs, fmt.Errorf("%s.image.size: at least 1GiB", key))
	}
	if info, ok := clonevol.Lookup(c.Backend); ok && info.ImageFS == "" {
		errs = append(errs, fmt.Errorf("%s.image: backend %s has no managed image (provide its file system yourself; zfs: zpool create <pool> <file>)", key, c.Backend))
	}
	f := c.ImageFile()
	if !filepath.IsAbs(f) {
		errs = append(errs, fmt.Errorf("%s.image.file: an absolute path is required", key))
	} else if u := filepath.Clean(c.URI); f == u || strings.HasPrefix(f, u+"/") {
		errs = append(errs, fmt.Errorf("%s.image.file: %s is inside uri %s (the image holds uri's file system)", key, f, u))
	}
	return errs
}

func validateCloneSizes(key string, x Volume) []error {
	var errs []error
	vol, err := ParseSize(x.MaxSize)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s.maxSize: %w", key, err))
	}
	base, err := ParseSize(x.Source.Clone.MaxSize)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s.source.clone.maxSize: %w", key, err))
	}
	if img, err := ParseSize(x.Source.Clone.Image.Size); err == nil && img > 0 && base > 0 && base*2 > img {
		errs = append(errs, fmt.Errorf("%s.source.clone.maxSize (%s) must be at most half of source.clone.image.size (%s): a refresh stages a new base next to the active one",
			key, x.Source.Clone.MaxSize, x.Source.Clone.Image.Size))
	}
	if vol > 0 && base > 0 && base >= vol {
		errs = append(errs, fmt.Errorf("%s.source.clone.maxSize (%s) must be smaller than %s.maxSize (%s): a fresh runner needs room to grow",
			key, x.Source.Clone.MaxSize, key, x.MaxSize))
	}
	return errs
}

func (r RefreshRule) validate(key string) []error {
	var errs []error
	if r.Result != "" && NormalizeResult(r.Result) == "" {
		errs = append(errs, fmt.Errorf("%s.result: %q is not a job result (success, failure, cancelled, skipped and their aliases)", key, r.Result))
	}
	if r.Repo == "" && len(r.Workflows) == 0 && len(r.Events) == 0 && r.Result == "" && len(r.Refs) == 0 && r.ProtectedRef == nil && r.Fork == nil {
		errs = append(errs, fmt.Errorf("%s: empty rule would match every job; set at least one of repo, workflows, events, result, refs, protectedRef", key))
	}
	for _, p := range append(append([]string{r.Repo}, r.Workflows...), r.Refs...) {
		if _, err := anchored(p); err != nil {
			errs = append(errs, fmt.Errorf("%s: %q: %w", key, p, err))
		}
	}
	return errs
}

func (p PrepareStep) validate(key string) []error {
	info, ok := clonevol.LookupStep(p.Type)
	if !ok {
		return []error{fmt.Errorf("%s.type: %q is not one of %v", key, p.Type, clonevol.StepNames())}
	}
	var errs []error
	for _, f := range p.set() {
		if !slices.Contains(info.Fields, f) {
			errs = append(errs, fmt.Errorf("%s.%s: not a field of type %s (fields: %v)", key, f, p.Type, info.Fields))
		}
	}
	if slices.Contains(info.Fields, "uid") && (p.UID == nil || p.GID == nil) {
		errs = append(errs, fmt.Errorf("%s: type %s needs uid and gid", key, p.Type))
	}
	if info.Validate != nil {
		for _, e := range info.Validate(p.Spec()) {
			errs = append(errs, fmt.Errorf("%s.%w", key, e))
		}
	}
	return errs
}

// anchored compiles a pattern as ^(?:p)$ ("" matches anything).
func anchored(p string) (*regexp.Regexp, error) {
	if p == "" {
		return regexp.MustCompile(".*"), nil
	}
	return regexp.Compile("^(?:" + p + ")$")
}

// NeedsRef: the rule tests the run's ref facts (an API lookup).
func (r RefreshRule) NeedsRef() bool {
	return len(r.Refs) > 0 || r.ProtectedRef != nil || r.Fork != nil
}

// MatchesRef: the ref fields of r match. fork set: it must equal the run's;
// otherwise a fork run never matches a rule on refs.
func (r RefreshRule) MatchesRef(ref string, protected, fork bool) bool {
	if r.Fork != nil {
		if *r.Fork != fork {
			return false
		}
	} else if fork && r.NeedsRef() {
		return false
	}
	if len(r.Refs) > 0 && !anyMatch(r.Refs, ref) {
		return false
	}
	return r.ProtectedRef == nil || *r.ProtectedRef == protected
}

// Matches: every set field of r except the ref ones matches the job facts.
func (r RefreshRule) Matches(repo, workflow, event, result string) bool {
	if r.Repo != "" && !matchAnchored(r.Repo, repo) {
		return false
	}
	if len(r.Workflows) > 0 && !anyMatch(r.Workflows, workflow) {
		return false
	}
	if len(r.Events) > 0 && !contains(r.Events, event) {
		return false
	}
	return r.Result == "" || NormalizeResult(r.Result) == NormalizeResult(result)
}

func matchAnchored(p, s string) bool {
	re, err := anchored(p)
	return err == nil && re.MatchString(s)
}

func anyMatch(ps []string, s string) bool {
	for _, p := range ps {
		if matchAnchored(p, s) {
			return true
		}
	}
	return false
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// DiskCapMounts: where the per-runner disk image (runner.resources.max
// .diskMB) is mounted in the runner. A volume at or below these paths
// would collide with it.
var DiskCapMounts = []string{"/var/lib/docker", "/home/runner/_work"}

// checkCloneDisk: no volume may be mounted where the runner disk cap
// already mounts its directories (a generic mount collision, not a rule
// about Docker).
func checkCloneDisk(c *Config) error {
	if c.Run.Resources.Max.DiskMB <= 0 && c.Run.Resources.Min.DiskMB <= 0 {
		return nil
	}
	for _, x := range c.Volumes.Clones() {
		m := filepath.Clean(x.MountPath)
		for _, d := range DiskCapMounts {
			if under(m, d) || under(d, m) {
				return fmt.Errorf("volumes.%s.mountPath %s and runner.resources.max/min.diskMB (which mounts %s) collide: use one (volumes.%s.maxSize limits the clone)",
					x.Name, m, d, x.Name)
			}
		}
	}
	return nil
}

// resultAliases: job result spellings (config and CI systems) -> canonical.
var resultAliases = map[string]string{
	"success": "success", "succeeded": "success", "successful": "success", "succeed": "success", "ok": "success", "passed": "success", "pass": "success",
	"failure": "failure", "failed": "failure", "fail": "failure", "failing": "failure", "error": "failure", "errored": "failure",
	"cancelled": "cancelled", "canceled": "cancelled", "cancel": "cancelled", "aborted": "cancelled",
	"skipped": "skipped", "skip": "skipped",
}

// NormalizeResult maps a job result to success | failure | cancelled |
// skipped ("" when unknown), case-insensitively.
func NormalizeResult(s string) string { return resultAliases[strings.ToLower(strings.TrimSpace(s))] }
