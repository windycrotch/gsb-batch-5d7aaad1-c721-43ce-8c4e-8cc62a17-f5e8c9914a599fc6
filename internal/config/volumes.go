package config

// Volumes: a map of named host mounts. Three names are predefined, managed
// volumes (directories owned by the runner uid):
//
//	shared    one directory, every runner of the profile          (/mnt/shared)
//	repo      <hostPath>/<owner>/<repo>, attached per job          (/mnt/repo)
//	workflow  <hostPath>/<owner>/<repo>/<workflow>, attached per job (/mnt/workflow)
//
// Any other name is an extra volume: an arbitrary host path (directory, file,
// socket, device...) bind-mounted as-is at container start. Extra volumes can
// expose anything on the host, including the docker socket, so host paths that
// break isolation require `unsafe: true` explicitly.
//
// mode (per volume) controls the mount:
//
//	r  read     always
//	w  write    otherwise mounted read-only
//	x  execute  otherwise mounted noexec (applies to the files inside)
//
// written as "rwx", "rx", "r", or octal-style "7"/"5"/"4". Defaults: "rwx" for
// the predefined volumes, "rx" for extra volumes. nosuid/nodev are always set
// on the predefined volumes; extra volumes keep the host's flags plus the mode.

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Predefined volume names.
const (
	VolShared   = "shared"
	VolRepo     = "repo"
	VolWorkflow = "workflow"
)

// PredefinedVolumes in fixed order.
var PredefinedVolumes = []string{VolShared, VolRepo, VolWorkflow}

var predefinedMount = map[string]string{VolShared: "/mnt/shared", VolRepo: "/mnt/repo", VolWorkflow: "/mnt/workflow"}

func isPredefined(name string) bool {
	_, ok := predefinedMount[name]
	return ok
}

var volumeNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Volume is one named mount. An empty HostPath disables it.
type Volume struct {
	HostPath  string `yaml:"hostPath,omitempty"`
	MountPath string `yaml:"mountPath,omitempty"`
	// Mode: r/w/x letters or a single octal digit; see package doc.
	Mode string `yaml:"mode,omitempty"`
	// Unsafe acknowledges an extra volume that breaks isolation (docker socket,
	// /proc, /sys, /dev, /, /var/lib/docker, ...). Not allowed on predefined volumes.
	Unsafe bool `yaml:"unsafe,omitempty"`
	// Flags: extra mount flags in the runner (allowlist; loosening ones
	// need Unsafe). See MountFlags.
	Flags []string `yaml:"flags,omitempty"`
	// MaxSize: a cloned volume's per-runner limit (base + its own growth;
	// "" = unlimited). rfc GHA-032.
	MaxSize string `yaml:"maxSize,omitempty"`
	// Source: where the data comes from. Unset: the directory hostPath.
	// source.clone: a per-runner copy-on-write clone (rfc GHA-032).
	Source VolumeSource `yaml:"source,omitempty"`
}

// VolumesConfig maps volume name -> volume. YAML merges per name and field, so a
// profile can override one field of one volume and inherit the rest.
type VolumesConfig map[string]Volume

// Get returns a volume by name (zero value if absent).
func (v VolumesConfig) Get(name string) Volume { return v[name] }

// Shared, Repo and Workflow return the predefined volumes.
func (v VolumesConfig) Shared() Volume   { return v[VolShared] }
func (v VolumesConfig) Repo() Volume     { return v[VolRepo] }
func (v VolumesConfig) Workflow() Volume { return v[VolWorkflow] }

// Extra returns enabled extra directory volumes sorted by name (cloned
// volumes: Clones).
func (v VolumesConfig) Extra() []NamedVolume {
	var out []NamedVolume
	for n, x := range v {
		if !isPredefined(n) && x.HostPath != "" && x.Source.Clone == nil {
			out = append(out, NamedVolume{n, x})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// NamedVolume is a volume with its name.
type NamedVolume struct {
	Name string
	Volume
}

// UnmarshalYAML merges into the existing map (yaml.v3 already does per key;
// this also merges FIELDS of an existing entry, so `volumes: {repo: {mode: rx}}`
// keeps the inherited hostPath).
func (v *VolumesConfig) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return errors.New("volumes: must be a mapping of name -> volume")
	}
	if *v == nil {
		*v = VolumesConfig{}
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		name := n.Content[i].Value
		cur := (*v)[name]
		b, err := yaml.Marshal(n.Content[i+1])
		if err != nil {
			return err
		}
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		if err := dec.Decode(&cur); err != nil && err.Error() != "EOF" {
			return fmt.Errorf("volumes.%s: %w", name, err)
		}
		(*v)[name] = cur
	}
	return nil
}

func (v VolumesConfig) clone() VolumesConfig {
	out := make(VolumesConfig, len(v))
	for k, x := range v {
		if x.Source.Clone != nil {
			c := *x.Source.Clone
			c.Refresh.When = append([]RefreshRule(nil), c.Refresh.When...)
			c.Refresh.Prepare = append([]PrepareStep(nil), c.Refresh.Prepare...)
			x.Source.Clone = &c
		}
		out[k] = x
	}
	return out
}

// applyVolumeDefaults fills mountPath and mode defaults.
func (v VolumesConfig) applyDefaults() {
	for n, x := range v {
		if x.Source.Clone != nil { // a runner's own clone: writable by default
			x.Source.Clone.applyDefaults()
			if x.Mode == "" {
				x.Mode = "rwx"
			}
			v[n] = x
			continue
		}
		if x.MountPath == "" {
			if mp, ok := predefinedMount[n]; ok {
				x.MountPath = mp
			}
		}
		if x.Mode == "" {
			if isPredefined(n) {
				x.Mode = "rwx"
			} else {
				x.Mode = "rx"
			}
		}
		v[n] = x
	}
}

// Perm is a parsed mode.
type Perm struct{ Read, Write, Exec bool }

// ParseMode accepts r/w/x letters (any order, "-" ignored) or one octal digit.
func ParseMode(s string) (Perm, error) {
	s = strings.TrimSpace(s)
	if len(s) == 1 && s[0] >= '0' && s[0] <= '7' {
		d := s[0] - '0'
		p := Perm{Read: d&4 != 0, Write: d&2 != 0, Exec: d&1 != 0}
		if !p.Read {
			return p, fmt.Errorf("mode %q: read is required", s)
		}
		return p, nil
	}
	var p Perm
	if s == "" {
		return p, errors.New("mode: empty")
	}
	for _, c := range s {
		switch c {
		case 'r':
			p.Read = true
		case 'w':
			p.Write = true
		case 'x':
			p.Exec = true
		case '-':
		default:
			return p, fmt.Errorf("mode %q: use r, w, x (e.g. rwx, rx, r) or one octal digit (7, 5, 4)", s)
		}
	}
	if !p.Read {
		return p, fmt.Errorf("mode %q: read is required", s)
	}
	return p, nil
}

// String renders a Perm as "rwx"-style.
func (p Perm) String() string {
	b := []byte("---")
	if p.Read {
		b[0] = 'r'
	}
	if p.Write {
		b[1] = 'w'
	}
	if p.Exec {
		b[2] = 'x'
	}
	return string(b)
}

var forbiddenManagedHostPaths = []string{"/", "/root", "/home", "/etc", "/var", "/var/lib", "/var/lib/docker",
	"/var/lib/containerd", "/var/lib/sysbox", "/var/run", "/run", "/usr", "/opt", "/srv", "/mnt", "/proc", "/sys", "/dev", "/boot", "/tmp"}

// unsafeHostPaths: an extra volume at or below these needs unsafe: true.
var unsafeHostPaths = []string{"/", "/proc", "/sys", "/dev", "/run", "/var/run", "/boot", "/etc", "/root", "/home",
	"/var/lib/docker", "/var/lib/containerd", "/var/lib/sysbox", "/var/lib/kubelet", "/usr", "/bin", "/sbin", "/lib", "/lib64"}

// reservedMountPaths are container paths a volume must not shadow.
var reservedMountPaths = []string{"/", "/home", "/home/runner", "/var/lib/docker", "/etc", "/usr", "/bin", "/sbin", "/lib",
	"/proc", "/sys", "/dev", "/run", "/var/run", "/tmp"}

func under(p, base string) bool { return p == base || base == "/" || strings.HasPrefix(p, base+"/") }

// IsUnsafeHostPath reports whether an extra volume host path breaks isolation.
func IsUnsafeHostPath(p string) bool {
	c := filepath.Clean(p)
	if strings.HasSuffix(c, ".sock") || strings.Contains(c, "docker.sock") || strings.Contains(c, "containerd.sock") {
		return true
	}
	for _, u := range unsafeHostPaths {
		if u == "/" {
			if c == "/" {
				return true
			}
			continue
		}
		if under(c, u) {
			return true
		}
	}
	return false
}

func (v VolumesConfig) validate() []error {
	names := make([]string, 0, len(v))
	for n := range v {
		names = append(names, n)
	}
	sort.Strings(names)
	var errs []error
	for _, n := range names {
		if !volumeNameRE.MatchString(n) {
			errs = append(errs, fmt.Errorf("volumes.%s: volume name must match %s", n, volumeNameRE))
			continue
		}
		errs = append(errs, validateFlags("volumes."+n, v[n])...)
		if v[n].Source.Clone != nil {
			errs = append(errs, validateClonedVolume(n, v[n])...)
			continue
		}
		errs = append(errs, validateVolume(n, v[n])...)
	}
	return append(errs, v.validateOverlaps(names)...)
}

// validateVolume checks one volume: name, mode, paths, reserved mounts and
// the host paths it may use (predefined vs extra, unsafe).
func validateVolume(n string, x Volume) []error {
	key := "volumes." + n
	var errs []error
	if _, err := ParseMode(x.Mode); err != nil {
		errs = append(errs, fmt.Errorf("%s.%w", key, err))
	}
	errs = append(errs, maxSizeNeedsClone(key, x)...)
	if x.HostPath == "" {
		return errs
	}
	if !filepath.IsAbs(x.HostPath) || !filepath.IsAbs(x.MountPath) {
		return append(errs, fmt.Errorf("%s: hostPath and mountPath must be absolute paths", key))
	}
	h, m := filepath.Clean(x.HostPath), filepath.Clean(x.MountPath)
	for _, bad := range reservedMountPaths {
		if m == bad {
			errs = append(errs, fmt.Errorf("%s.mountPath: %s is reserved in the runner", key, m))
		}
	}
	if isPredefined(n) {
		return append(errs, validateManagedHostPath(key, h, x.Unsafe)...)
	}
	if IsUnsafeHostPath(h) && !x.Unsafe {
		errs = append(errs, fmt.Errorf("%s.hostPath: %s gives runners access to the host (sockets, /proc, /sys, /dev, docker state, ...); "+
			"set %s.unsafe: true to allow it deliberately", key, h, key))
	}
	return errs
}

// validateManagedHostPath: predefined volumes are daemon-managed dirs; never
// unsafe, never a system path.
func validateManagedHostPath(key, h string, unsafe bool) []error {
	var errs []error
	if unsafe {
		errs = append(errs, fmt.Errorf("%s.unsafe: not allowed on predefined volumes", key))
	}
	for _, bad := range forbiddenManagedHostPaths {
		if h == bad {
			errs = append(errs, fmt.Errorf("%s.hostPath: %s is not allowed; use a dedicated directory", key, h))
		}
	}
	if IsUnsafeHostPath(h) {
		errs = append(errs, fmt.Errorf("%s.hostPath: %s is not allowed for a managed volume", key, h))
	}
	return errs
}

// validateOverlaps: no two enabled volumes may overlap (every mount point,
// and managed host dirs).
func (v VolumesConfig) validateOverlaps(names []string) []error {
	var errs []error
	for i := 0; i < len(names); i++ {
		for k := i + 1; k < len(names); k++ {
			errs = append(errs, overlap(names[i], names[k], v[names[i]], v[names[k]])...)
		}
	}
	return errs
}

func overlap(na, nb string, a, b Volume) []error {
	a, b = a.effective(), b.effective()
	if a.HostPath == "" || b.HostPath == "" {
		return nil
	}
	var errs []error
	an, bn := "volumes."+na, "volumes."+nb
	am, bm := filepath.Clean(a.MountPath), filepath.Clean(b.MountPath)
	if under(am, bm) || under(bm, am) {
		errs = append(errs, fmt.Errorf("%s.mountPath and %s.mountPath must not contain each other (%s, %s)", an, bn, am, bm))
	}
	ah, bh := filepath.Clean(a.HostPath), filepath.Clean(b.HostPath)
	if (isPredefined(na) || isPredefined(nb)) && (under(ah, bh) || under(bh, ah)) {
		errs = append(errs, fmt.Errorf("%s.hostPath and %s.hostPath must not contain each other (%s, %s)", an, bn, ah, bh))
	}
	return errs
}

// effective: for overlap checks a cloned volume occupies its uri on the host.
func (x Volume) effective() Volume {
	if x.Source.Clone != nil {
		x.HostPath = x.Source.Clone.URI
	}
	return x
}

// --- dynamic keys: flags and env ---------------------------------------------

var volumeFields = []string{"hostPath", "mountPath", "mode", "unsafe"}

// setVolumeField sets volumes.<name>.<field> = value.
func (v *VolumesConfig) setVolumeField(name, field, value string) error {
	if !volumeNameRE.MatchString(name) {
		return fmt.Errorf("volume name %q must match %s", name, volumeNameRE)
	}
	if *v == nil {
		*v = VolumesConfig{}
	}
	x := (*v)[name]
	switch field {
	case "hostPath":
		x.HostPath = value
	case "mountPath":
		x.MountPath = value
	case "mode":
		if _, err := ParseMode(value); err != nil {
			return err
		}
		x.Mode = value
	case "unsafe":
		switch strings.ToLower(value) {
		case "true", "1", "yes":
			x.Unsafe = true
		case "false", "0", "no", "":
			x.Unsafe = false
		default:
			return fmt.Errorf("unsafe: %q is not a boolean", value)
		}
	default:
		return fmt.Errorf("unknown volume field %q (want %s)", field, strings.Join(volumeFields, ", "))
	}
	(*v)[name] = x
	return nil
}

// parseVolumeKey splits "volumes.<name>.<field>".
func parseVolumeKey(key string) (name, field string, ok bool) {
	rest, ok := strings.CutPrefix(key, "volumes.")
	if !ok {
		return "", "", false
	}
	name, field, ok = strings.Cut(rest, ".")
	return name, field, ok && name != "" && field != ""
}

// VolumeOverride is a volumes.<name>.<field> value from env or flags.
type VolumeOverride struct {
	Profile, Name, Field, Value, Source string
}

// envVolumeField maps upper-case env field names back to fields.
func envVolumeField(s string) (string, bool) {
	for _, f := range volumeFields {
		if strings.ToUpper(f) == s {
			return f, true
		}
	}
	return "", false
}

// parseEnvVolume parses "<NAME>_<FIELD>" ("_" inside NAME stands for "-").
func parseEnvVolume(rest string) (name, field string, ok bool) {
	i := strings.LastIndex(rest, "_")
	if i <= 0 {
		return "", "", false
	}
	field, ok = envVolumeField(rest[i+1:])
	if !ok {
		return "", "", false
	}
	return strings.ToLower(strings.ReplaceAll(rest[:i], "_", "-")), field, true
}

// VolumesHelp documents volumes for -h.
func VolumesHelp() string {
	return `Volumes (map volumes.<name>; same fields for every volume):
  Predefined, managed (dirs owned by uid 1001; default mode rwx, nosuid,nodev):
    shared    <hostPath>                                every runner      /mnt/shared   RUNNER_SHARED_DIR
    repo      <hostPath>/<owner>/<repo>                 per job (on start) /mnt/repo     RUNNER_REPO_DIR
    workflow  <hostPath>/<owner>/<repo>/<workflow>      per job (on start) /mnt/workflow RUNNER_WORKFLOW_DIR
  Any other name: extra volume, one of
    - a host path (hostPath: dir, file, socket, device) bind-mounted as-is at container
      start; default mode rx. Paths that break isolation (docker or containerd sockets,
      /proc, /sys, /dev, /, /etc, /var/lib/docker, ...) need unsafe: true.
    - a cloned volume (source.clone, rfc GHA-032, config file only): every runner gets a
      writable copy-on-write clone of a shared base at mountPath; selected finished jobs
      refresh the base. Any name, any path, any number of them; default mode rwx,
      nosuid,nodev. Nothing is specific to the contents: mountPath /var/lib/docker
      makes it the runner's Docker state (images, build cache already there).
  Fields:
    hostPath   host path; empty disables the volume
    mountPath  path in the runner (required for extra volumes)
    mode       r, w, x letters or one octal digit: rwx/7, rx/5 (default extra), r/4
               without w -> read-only; without x -> noexec. Enforced by the kernel;
               the job cannot remount it.
    flags      extra mount flags: ro, noexec, nosuid, nodev (restricting, always
               allowed); suid, dev (lift the nosuid,nodev default; need unsafe: true)
    unsafe     true to allow an isolation-breaking hostPath or a loosening flag
    maxSize    cloned volumes: per-runner limit, base + own growth (quota)
    source     clone: see below
  CLI:  --volumes.<name>.<field> value   (--aux.<p>.volumes.<name>.<field> for a profile)
  Env:  RUNBOX_VOLUMES_<NAME>_<FIELD>   (RUNBOX_AUX_<P>_VOLUMES_<NAME>_<FIELD>)
  Profiles inherit every volume from the root and may override any field or add volumes.
  Cloned volume example (the runner's Docker state):
    dockerdata:
      mountPath: /var/lib/docker
      maxSize: 80GiB                  # per runner, base + growth (quota); empty = unlimited
      source:
        clone:
          backend: btrfs              # or zfs
          uri: /srv/runbox/docker     # on btrfs (or a zfs dataset mountpoint), or:
          image:                      # no spare disk: the daemon (root) mounts a btrfs image at uri
            size: 200GiB              # sparse; raise + reload = grown live; >= 2x clone.maxSize
            file: /srv/runbox/docker.img # default <uri>.img
            preallocate: true         # reserve it now: it can never grow into the host disk
          maxSize: 50GiB              # a base never exceeds this
          space:                      # free-space levels, on top of slack; size or % of the file system
            slack: 1GiB               # never used (room to log in)
            reserve: 5GiB             # below: no clone, no promotion, the profile's jobs queue
            warn: 20%                 # below: alarm
          refresh:
            interval: 10m             # new data visible no sooner than this
            when:                     # rules ORed, fields ANDed, anchored regexps
              - {repo: org/app, workflows: ['build\.ya?ml'], events: [push],
                 refs: [refs/heads/main], protectedRef: true, result: success}
              - {repo: org/app, events: [pull_request], fork: false, result: success}   # same-repo PRs
            prepare: [{type: files, delete: ['containers/.*']}]
  Without image, uri must already be on the backend's file system (runbox creates
  none). refs/protectedRef are read from the GitHub REST API: the App needs repository
  Actions: Read (+ Contents: Read for protectedRef); checked at start. result accepts
  success, failure, cancelled, skipped and aliases (succeeded, failed, canceled, ...).
  Roll back a bad base: -volume-rollback <volume> -profile <p>. Full example: examples/19.
`
}
