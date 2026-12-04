package config

// Profiles: one runbox process can serve several GitHub connections
// (orgs, repos, Apps, installations). Each profile = one scale set + listener.
//
//   - The root of the config is the "default" profile. It is active only when
//     it has a url; otherwise it is just the template aux profiles inherit from.
//   - aux.<name> overrides any non-global key of the root, for that profile only
//     (YAML: aux: {gloss: {app: {installationID: 2}}}, flags: --aux.gloss.app.installationID 2,
//     env: RUNBOX_AUX_GLOSS_APP_INSTALLATIONID=2).
//   - Precedence per profile: root (defaults < file < env < flags) < aux file < aux env < aux flags.
//   - Global keys (logLevel, logFormat, metrics.*, runner.runtime, runner.network, registryCache.*,
//     dns.*, ...: options marked root()) are root-only.
//   - Bounded keys: the root value is an absolute limit. Ceilings (maxRunners,
//     runner.resources.max.*, maxLifetime, idleTimeout) may only be lowered
//     by a profile; floors (minRunners) may only be raised.
//   - Runner bounds: the root minRunners/maxRunners are absolute. A profile may
//     only lower maxRunners and raise minRunners; all profiles together never run
//     more than the root maxRunners (enforced at runtime by a shared budget), and
//     the sum of profile minRunners must fit within it (checked here).

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultProfile is the name of the root profile.
const DefaultProfile = "default"

// RootMetricsName is the root profile's name in metrics (rfc GHA-017); it is
// reserved, so no aux profile can collide with it there.
const RootMetricsName = "root"

// reservedProfileNames can't be used for aux profiles.
var reservedProfileNames = map[string]string{
	DefaultProfile:  "reserved for the root profile",
	RootMetricsName: "reserved: it is the root profile's name in metrics",
}

var profileNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// rootOnlyKeys are dotted keys an aux profile may not set.
func rootOnlyKeys() map[string]bool {
	m := map[string]bool{"aux": true}
	for _, o := range options {
		if o.rootOnly {
			m[o.key] = true
		}
	}
	return m
}

func checkRootOnly(n *yaml.Node, prefix string, ro map[string]bool) error {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := prefix + n.Content[i].Value
		if ro[k] {
			return fmt.Errorf("%s is global and can only be set at the root", k)
		}
		if err := checkRootOnly(n.Content[i+1], k+".", ro); err != nil {
			return err
		}
	}
	return nil
}

// AuxOverride is one aux value from the environment or the command line.
type AuxOverride struct {
	Profile, Key, Value, Source string
}

// Profile is one fully resolved, validated connection.
type Profile struct {
	ID string // "default" or the aux name. (Config.Name is the scale set name.)
	*Config
}

// MetricsName is the profile's "profile" label in metrics: "root" for the
// root profile, else the aux name.
func (p Profile) MetricsName() string {
	if p.ID == DefaultProfile {
		return RootMetricsName
	}
	return p.ID
}

// Resolved is the complete runtime configuration.
type Resolved struct {
	LogLevel      string
	LogFormat     string
	MetricsListen string
	Metrics       MetricsConfig // root metrics.* (rfc GHA-013)
	GlobalMin     int           // root minRunners: floor for every profile
	GlobalMax     int           // root maxRunners: cap across all profiles together
	RegistryCache RegistryCacheConfig
	DNS           DNSConfig // rfc GHA-018 (root only)
	// rfc GHA-009 (root only)
	User string // drop to this user after the root phase ("" = stay root)
	// Config source and reload (rfc GHA-029; CLI/env only).
	ConfigSource ConfigSource
	Network      NetworkConfig // firewall exceptions
	Limits       LimitsConfig  // server-wide slice for all runners
	Host         HostConfig    // rfc GHA-011: capacity/reserve for runner mins
	Profiles     []Profile     // root first (if active), then aux by name
	// rootCfg: the fully resolved root config (for -print-config of the
	// global keys; never used to run anything).
	rootCfg *Config
}

// Names returns the active profile names.
func (r *Resolved) Names() []string {
	out := make([]string, len(r.Profiles))
	for i, p := range r.Profiles {
		out[i] = p.ID
	}
	return out
}

func checkProfileName(n string) error {
	if why, ok := reservedProfileNames[n]; ok {
		return fmt.Errorf("aux profile name %q is %s", n, why)
	}
	if !profileNameRE.MatchString(n) {
		return fmt.Errorf("aux profile name %q: must match %s", n, profileNameRE)
	}
	return nil
}

// Resolve builds and validates every active profile. root must already have
// defaults, file, env and flags applied (but not be finalized).
func Resolve(root *Config, env, flags []AuxOverride) (*Resolved, error) {
	return ResolveFor(HostCapabilities(), root, env, flags)
}

// ResolveWithoutSecrets resolves like Resolve but never reads secret files
// (the GitHub App key). For `runbox registry-cache`, which runs as an
// unprivileged user and only needs the registry cache section and runner.registries.
func ResolveWithoutSecrets(root *Config, env, flags []AuxOverride) (*Resolved, error) {
	return resolve(HostCapabilities(), root, env, flags, true)
}

// ResolveFor resolves against the capabilities of a given platform (tests).
func ResolveFor(caps Capabilities, root *Config, env, flags []AuxOverride) (*Resolved, error) {
	return resolve(caps, root, env, flags, false)
}

func resolve(caps Capabilities, root *Config, env, flags []AuxOverride, skipSecrets bool) (*Resolved, error) {
	if err := validateGlobal(root); err != nil {
		return nil, err
	}
	names, err := profileNames(root, env, flags)
	if err != nil {
		return nil, err
	}
	res := &Resolved{LogLevel: root.LogLevel, LogFormat: root.LogFormat, MetricsListen: root.Metrics.Listen, Metrics: root.Metrics,
		GlobalMin: root.MinRunners, GlobalMax: root.MaxRunners, RegistryCache: root.RegistryCache, DNS: root.DNS, rootCfg: root,
		User: root.User, Network: root.Network, Limits: root.Limits, Host: root.Host,
		ConfigSource: root.ConfigSource}
	var errs []error
	if root.URL != "" || len(names) == 0 {
		p := root.clone()
		if err := p.finalize(DefaultProfile, skipSecrets); err != nil {
			errs = append(errs, prefixErr(DefaultProfile, err))
		} else {
			res.Profiles = append(res.Profiles, Profile{ID: DefaultProfile, Config: p})
		}
	}
	for _, n := range names {
		p, err := auxProfile(root, n, env, flags, skipSecrets)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		res.Profiles = append(res.Profiles, Profile{ID: n, Config: p})
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := checkResolved(caps, root, res); err != nil {
		return nil, err
	}
	return res, nil
}

// profileNames: every aux profile named in the file, env or flags, sorted.
func profileNames(root *Config, env, flags []AuxOverride) ([]string, error) {
	names := map[string]bool{}
	var errs []error
	for n := range root.Aux {
		if err := checkProfileName(n); err != nil {
			errs = append(errs, fmt.Errorf("aux: %w", err))
		}
		names[n] = true
	}
	for _, o := range append(append([]AuxOverride{}, env...), flags...) {
		names[o.Profile] = true
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	return sorted, nil
}

// auxProfile: the root with aux profile n's file, env and flag overrides.
func auxProfile(root *Config, n string, env, flags []AuxOverride, skipSecrets bool) (*Config, error) {
	p := root.clone()
	// Never inherit the root's container name prefix: it would make two
	// profiles' runners indistinguishable by name (default: rbx-<profile>-).
	p.Run.NamePrefix = ""
	if node, ok := root.Aux[n]; ok {
		if err := overlayNode(p, &node); err != nil {
			return nil, fmt.Errorf("aux.%s: %w", n, err)
		}
	}
	if err := applyOverrides(p, n, env); err != nil {
		return nil, err
	}
	if err := applyOverrides(p, n, flags); err != nil {
		return nil, err
	}
	if err := p.finalize(n, skipSecrets); err != nil {
		return nil, prefixErr("aux."+n, err)
	}
	return p, nil
}

// checkResolved: checks across profiles and against the platform.
func checkResolved(caps Capabilities, root *Config, res *Resolved) error {
	if err := crossCheck(res.Profiles); err != nil {
		return err
	}
	if err := checkBounds(root, res); err != nil {
		return err
	}
	var errs []error
	for _, p := range res.Profiles {
		errs = append(errs, caps.check(p.ID, p.Config)...)
		errs = append(errs, caps.checkBackend(p.ID, p.Config)...)
		if err := checkRuntimeAllowed(p.ID, p.Config, root.Run.AllowedRuntimes); err != nil {
			errs = append(errs, err)
		}
		for _, e := range checkRegistries(p.Config, root.RegistryCache) {
			errs = append(errs, prefixErr(profilePath(p.ID), e))
		}
		for _, e := range checkRunnerDNS(caps, p.Config, root.DNS) {
			errs = append(errs, prefixErr(profilePath(p.ID), e))
		}
	}
	return errors.Join(errs...)
}

func profilePath(id string) string {
	if id == DefaultProfile {
		return DefaultProfile
	}
	return "aux." + id
}

func prefixErr(profile string, err error) error {
	lines := strings.Split(err.Error(), "\n")
	for i := range lines {
		lines[i] = profile + ": " + lines[i]
	}
	return errors.New(strings.Join(lines, "\n"))
}
