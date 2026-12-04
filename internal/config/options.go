package config

import (
	"encoding/json"
	"flag"
	"fmt"
	"github.com/bigbadbyte/runbox/internal/brand"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Drivers lists the CI drivers this build supports (keep in sync with
// internal/driver/*; a test checks the registry matches).
var Drivers = []string{"github"}

func knownDriver(d string) bool {
	for _, x := range Drivers {
		if x == d {
			return true
		}
	}
	return false
}

// DefaultRunnerImage is the released runner image; the release workflow pins the
// tag via -ldflags "-X .../config.DefaultRunnerImage=...".
var DefaultRunnerImage = "ghcr.io/bigbadbyte/runbox/gha-runner:latest"

type kind int

// bound: the root value of a numeric option is an absolute limit for profiles.
type bound int

const (
	boundNone    bound = iota
	boundCeiling       // profile may only lower it (<= root)
	boundFloor         // profile may only raise it (>= root)
)

const (
	kString kind = iota
	kInt
	kNumber
	kStringList
	kDuration
	kBool
	kRules // registryCache.rules: list of objects (YAML/JSON)
)

// option is the single source of truth for one config key.
type option struct {
	key    string // dotted YAML path == CLI flag name, e.g. "app.clientID"
	kind   kind
	def    string // default in flag syntax ("" = none)
	desc   string
	enum   []string
	enumFn func() []string // enum computed on use (registries filled at init)
	min    *float64
	max    *float64
	attrs
	bound   bound // how a profile value relates to the root value
	set     func(c *Config, v string) error
	get     func(c *Config) string
	example string
}

// attrs: an option's boolean attributes.
type attrs struct {
	secret   bool // never printed by -print-config
	rootOnly bool // global: not overridable per aux profile
	// zeroUnlimited: 0 means "no limit" (for ceilings: root 0 caps nothing)
	zeroUnlimited bool
	cliOnlyKey    bool // CLI/env only: refused in a config file (config.*, rfc GHA-029)
}

func fptr(v float64) *float64 { return &v }

func str(p func(*Config) *string) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error { *p(c) = v; return nil }, func(c *Config) string { return *p(c) }
}

func integer(p func(*Config) *int) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("not an integer: %q", v)
			}
			*p(c) = n
			return nil
		}, func(c *Config) string {
			return strconv.Itoa(*p(c))
		}
}

func int64v(p func(*Config) *int64) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return fmt.Errorf("not an integer: %q", v)
			}
			*p(c) = n
			return nil
		}, func(c *Config) string {
			return strconv.FormatInt(*p(c), 10)
		}
}

func float(p func(*Config) *float64) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return fmt.Errorf("not a number: %q", v)
			}
			*p(c) = n
			return nil
		}, func(c *Config) string {
			return strconv.FormatFloat(*p(c), 'f', -1, 64)
		}
}

func boolean(p func(*Config) *bool) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("not a boolean: %q", v)
			}
			*p(c) = b
			return nil
		}, func(c *Config) string {
			return strconv.FormatBool(*p(c))
		}
}

func dur(p func(*Config) *Duration) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error { return p(c).Set(v) }, func(c *Config) string { return p(c).String() }
}

// list: a flag value is comma-separated; "" clears the list.
func list(p func(*Config) *[]string) (func(*Config, string) error, func(*Config) string) {
	return func(c *Config, v string) error {
			out := []string{}
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
			*p(c) = out
			return nil
		}, func(c *Config) string {
			return strings.Join(*p(c), ",")
		}
}

func mk(key string, k kind, def, desc string, sg func() (func(*Config, string) error, func(*Config) string)) option {
	s, g := sg()
	return option{key: key, kind: k, def: def, desc: desc, set: s, get: g}
}

var options = buildOptions()

// optionGroups lists the option sets in help/schema order. A new key goes
// into its group as one entry (attributes via root(), ceiling(), ...); a
// new group is one function here.
var optionGroups = []func() []option{
	scalesetOptions,
	credentialsOptions,
	runnerOptions,
	timeoutOptions,
	sandboxOptions,
	resourcesOptions,
	globalOptions,
	metricsOptions,
	registrycacheOptions,
	dnsOptions,
	configSrcOptions,
}

func buildOptions() []option {
	var o []option
	for _, g := range optionGroups {
		o = append(o, g()...)
	}
	for i := range o {
		if strings.HasPrefix(o[i].key, "registryCache.") || strings.HasPrefix(o[i].key, "dns.") {
			o[i].rootOnly = true // one registry cache / DNS forwarder per host
		}
	}
	return o
}

// Attribute modifiers for option entries.

func (o option) root() option               { o.rootOnly = true; return o }
func (o option) secretValue() option        { o.secret = true; return o }
func (o option) ceiling() option            { o.bound = boundCeiling; return o }
func (o option) floor() option              { o.bound = boundFloor; return o }
func (o option) minimum(v float64) option   { o.min = fptr(v); return o }
func (o option) choices(v ...string) option { o.enum = v; return o }

// choicesFrom: an enum read when help/schema are built, not at package init
// (backends register in their own init, after this package's vars).
func (o option) choicesFrom(f func() []string) option { o.enumFn = f; return o }

// choiceList: the option's enum (static or computed).
func (o option) choiceList() []string {
	if o.enumFn != nil {
		return o.enumFn()
	}
	return o.enum
}

// unlimitedCeiling: a ceiling where 0 means unlimited (root 0 caps
// nothing; under a capped root a profile can't go back to 0).
func (o option) unlimitedCeiling() option {
	o.bound, o.zeroUnlimited = boundCeiling, true
	return o
}

// flagValue adapts an option to flag.Value; it records which flags were set so
// only explicit flags override the file.
type flagValue struct {
	o   option
	raw *string
	hit *bool
}

func (f flagValue) String() string { return "" }
func (f flagValue) Set(v string) error {
	*f.raw, *f.hit = v, true
	return nil
}

// Flags registers one --<dotted.key> flag per option on fs and returns an
// apply function that overlays only the flags actually given onto a Config.
func Flags(fs *flag.FlagSet) func(c *Config) error {
	type reg struct {
		o   option
		raw string
		hit bool
	}
	regs := make([]*reg, len(options))
	for i, o := range options {
		r := &reg{o: o}
		regs[i] = r
		usage := o.desc
		if o.def != "" {
			usage += fmt.Sprintf(" (default %q)", o.def)
		}
		if e := o.choiceList(); len(e) > 0 {
			usage += " [" + strings.Join(e, "|") + "]"
		}
		usage += " " + o.profileRule() + " " + o.reloadRule()
		fs.Var(flagValue{o: o, raw: &r.raw, hit: &r.hit}, o.key, usage)
	}
	return func(c *Config) error {
		for _, r := range regs {
			if !r.hit {
				continue
			}
			if err := r.o.set(c, r.raw); err != nil {
				return fmt.Errorf("--%s: %w", r.o.key, err)
			}
		}
		return nil
	}
}

// ApplyEnv overlays RUNBOX_<KEY> environment variables (dots -> "_",
// upper-case, e.g. RUNBOX_APP_CLIENTID; GHA_SCALESET_<KEY> too in 1.x,
// legacyenv.go). Lets secrets like the token stay out of argv. Precedence:
// defaults < file < env < flags.
func ApplyEnv(c *Config, getenv func(string) (string, bool)) error {
	getenv = deprecatedEnv(legacyEnvLookup(getenv))
	// Exact names only, so RUNBOX_AUX_* (see AuxEnv) never matches here.
	for _, o := range options {
		if strings.HasPrefix(o.key, "volumes.") {
			continue
		}
		if v, ok := getenv(EnvName(o.key)); ok {
			if err := o.set(c, v); err != nil {
				return fmt.Errorf("%s: %w", EnvName(o.key), err)
			}
		}
	}
	return nil
}

// EnvName returns the environment variable for a dotted key.
func EnvName(key string) string { return brand.EnvPrefix + envSuffix(key) }

// EnvNames returns every env name a key is read from: EnvName and, in 1.x,
// the GHA_SCALESET_ one (e.g. to scrub a secret from both).
func EnvNames(key string) []string {
	return []string{EnvName(key), brand.LegacyEnvPrefix + envSuffix(key)}
}

func envSuffix(key string) string { return strings.ToUpper(strings.ReplaceAll(key, ".", "_")) }

func optionByKey(key string) (option, bool) {
	for _, o := range options {
		if o.key == key {
			return o, true
		}
	}
	return option{}, false
}

// profileRule is the short per-option tag shown in flag help and the schema.
func (o option) profileRule() string {
	switch {
	case o.rootOnly:
		return "{global: root only}"
	case o.bound == boundCeiling:
		return "{profile: may only lower root value}"
	case o.bound == boundFloor:
		return "{profile: may only raise root value}"
	}
	return "{profile: free override}"
}

// ProfileRulesHelp explains, per option, how aux profiles relate to the root.
// Generated from the option table, so help text cannot drift from enforcement.
func ProfileRulesHelp() string {
	global, ceil, floor, free := optionsByRule()
	var b strings.Builder
	b.WriteString(profilesIntroHelp)
	b.WriteString(wrapKeys(global))
	b.WriteString(ceilingHelp)
	b.WriteString(wrapKeys(ceil))
	b.WriteString(ceilingNoteHelp + floorHelp)
	b.WriteString(wrapKeys(floor))
	b.WriteString(floorNoteHelp + freeHelp)
	b.WriteString(wrapKeys(free))
	b.WriteString(freeNoteHelp)
	return b.String()
}

func optionsByRule() (global, ceil, floor, free []string) {
	for _, o := range options {
		switch {
		case o.rootOnly:
			global = append(global, o.key)
		case o.bound == boundCeiling:
			ceil = append(ceil, o.key)
		case o.bound == boundFloor:
			floor = append(floor, o.key)
		default:
			free = append(free, o.key)
		}
	}
	return global, ceil, floor, free
}

// wrapKeys lists keys comma-separated, indented, wrapped at 100 columns.
func wrapKeys(keys []string) string {
	var b strings.Builder
	line := "      "
	for i, k := range keys {
		if i < len(keys)-1 {
			k += ","
		}
		if len(line)+len(k)+1 > 100 {
			b.WriteString(line + "\n")
			line = "      "
		}
		line += " " + k
	}
	return b.String() + line + "\n"
}

const profilesIntroHelp = `Profiles (one daemon, several GitHub orgs/repos/clients):
  The root of the config is the "default" profile ("root" in metrics; active only when it has a url).
  aux.<name> adds a profile: its own scale set + listener, with values overriding
  the root for that profile only:
    file:  aux: {gloss: {url: https://github.com/gloss, app: {installationID: 2}}}
    flag:  --aux.gloss.app.installationID 2
    env:   RUNBOX_AUX_GLOSS_APP_INSTALLATIONID=2
  Per profile: root (defaults < file < env < flags) < aux file < aux env < aux flags.

  How each option relates to the root:

    GLOBAL - set at the root only; a profile may not set it:
`

const ceilingHelp = `
    CAPPED BY ROOT (ceiling) - a profile inherits the root value and may only LOWER it:
`

const ceilingNoteHelp = `      maxRunners is also a server-wide cap: all profiles together never run more
      than the root maxRunners at once (extra jobs stay queued in GitHub).
`

const floorHelp = `
    RAISED FROM ROOT (floor) - a profile inherits the root value and may only RAISE it:
`

const floorNoteHelp = `      The sum of all active profiles' minRunners must fit within the root maxRunners.
`

const freeHelp = `
    UP TO EACH PROFILE - inherited from the root, freely overridable:
`

const freeNoteHelp = `       volumes.<name>.* (all fields of every volume, and new volumes; see "Volumes")
      Exceptions: runner.namePrefix is never inherited (default rbx-<profile>-);
      two profiles may not register the same scale set (url + runnerGroup + name);
      profiles of different GitHub owners may not share a volumes.*.hostPath
      (repo and workflow volumes are already split per owner/repo, so they may be shared).
`

// numeric returns an option's value as a comparable number (durations in ns).
func (o option) numeric(c *Config) (float64, bool) {
	v := o.get(c)
	if o.kind == kDuration {
		d, err := time.ParseDuration(v)
		return float64(d), err == nil
	}
	f, err := strconv.ParseFloat(v, 64)
	return f, err == nil
}

// Dump renders the resolved config: global keys, then every key of every
// active profile as "[profile]" sections (secrets masked).
func Dump(r *Resolved) string {
	var b strings.Builder
	fmt.Fprintf(&b, "global.minRunners=%d\nglobal.maxRunners=%d\n", r.GlobalMin, r.GlobalMax)
	// global (root-only) keys, from the resolved root
	if r.rootCfg != nil {
		dumpOptions(&b, r.rootCfg, true)
	} else {
		fmt.Fprintf(&b, "logLevel=%s\nlogFormat=%s\nmetrics.listen=%s\nmetrics.perRun.enabled=%t\n", r.LogLevel, r.LogFormat, r.MetricsListen, r.Metrics.PerRun.Enabled)
	}
	for _, p := range r.Profiles {
		fmt.Fprintf(&b, "\n[%s]\n", p.ID)
		dumpOptions(&b, p.Config, false)
		dumpVolumes(&b, p.Volumes)
	}
	return b.String()
}

// dumpOptions writes key=value for the root-only (rootOnly) or the profile
// options of c, secrets masked.
func dumpOptions(b *strings.Builder, c *Config, rootOnly bool) {
	for _, o := range options {
		if o.rootOnly != rootOnly {
			continue
		}
		v := o.get(c)
		if o.secret && v != "" {
			v = "***"
		}
		fmt.Fprintf(b, "%s=%s\n", o.key, v)
	}
}

func dumpVolumes(b *strings.Builder, vs VolumesConfig) {
	names := make([]string, 0, len(vs))
	for n := range vs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		x := vs[n]
		fmt.Fprintf(b, "volumes.%s.hostPath=%s\nvolumes.%s.mountPath=%s\nvolumes.%s.mode=%s\nvolumes.%s.unsafe=%t\n",
			n, x.HostPath, n, x.MountPath, n, x.Mode, n, x.Unsafe)
		if len(x.Flags) > 0 { // only when set: existing output unchanged
			fmt.Fprintf(b, "volumes.%s.flags=%s\n", n, strings.Join(x.Flags, ","))
		}
		dumpClone(b, n, x) // rfc GHA-032; only when configured
	}
}

// dumpClone prints a cloned volume's settings (nothing for other volumes,
// so existing -print-config output is unchanged).
func dumpClone(b *strings.Builder, n string, x Volume) {
	c := x.Source.Clone
	if c == nil {
		return
	}
	p := "volumes." + n
	fmt.Fprintf(b, "%s.maxSize=%s\n%s.source.clone.backend=%s\n%s.source.clone.uri=%s\n%s.source.clone.maxSize=%s\n%s.source.clone.refresh.interval=%s\n",
		p, x.MaxSize, p, c.Backend, p, c.URI, p, c.MaxSize, p, c.Refresh.Interval.Duration)
	w, _ := json.Marshal(c.Refresh.When)
	pr, _ := json.Marshal(c.Refresh.Prepare)
	fmt.Fprintf(b, "%s.source.clone.refresh.when=%s\n%s.source.clone.refresh.prepare=%s\n", p, w, p, pr)
	if c.Managed() {
		fmt.Fprintf(b, "%s.source.clone.image.size=%s\n%s.source.clone.image.file=%s\n%s.source.clone.image.preallocate=%t\n",
			p, c.Image.Size, p, c.ImageFile(), p, c.Image.Preallocate)
	}
}

// concat joins option groups.
func concat(groups ...[]option) []option {
	var out []option
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}
