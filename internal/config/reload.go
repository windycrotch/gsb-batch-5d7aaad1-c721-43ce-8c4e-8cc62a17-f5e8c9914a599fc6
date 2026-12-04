package config

import (
	"sort"
	"strings"
)

// Reload classes (rfc GHA-029 §4): what a change of an option does while
// the daemon runs.
const (
	// ReloadLive: read at the point of use; the next decision or the next
	// runner sees it. Running runners keep theirs.
	ReloadLive = "live"
	// ReloadProfile: that profile's listener and scaler restart (its
	// runners are kept and re-adopted).
	ReloadProfile = "profile"
	// ReloadRestart: needs root (firewall, network, slices, privilege
	// helper, user:) or another service: graceful self-restart (busy
	// runners are adopted by the new process).
	ReloadRestart = "restart"
)

// reloadByPrefix: the class of every option, by key prefix (longest match
// wins). Every option must match (TestEveryOptionHasReloadClass), so a new
// option can't silently miss a reload.
var reloadByPrefix = map[string]string{
	// read where used
	"minRunners":   ReloadLive,
	"runner.image": ReloadLive, "runner.imageAuth": ReloadLive,
	"runner.timeouts": ReloadLive, "runner.resources.max": ReloadLive,
	"runner.sandbox": ReloadLive, "runner.priority": ReloadLive, "runner.resources.advertise": ReloadLive,
	"runner.sticky": ReloadLive, "runner.dns.fallback": ReloadLive,
	"logLevel": ReloadLive,
	// the profile's CI session / scale set (maxRunners: also GitHub's
	// listener cap, set when the session opens)
	"maxRunners": ReloadProfile, "driver": ReloadProfile, "url": ReloadProfile, "name": ReloadProfile, "labels": ReloadProfile,
	"runnerGroup": ReloadProfile, "app": ReloadProfile, "token": ReloadProfile,
	"runner.runtime": ReloadProfile, "runner.dns.aaaa": ReloadProfile,
	// fixed in the scaler at start: name prefix (identifies its runners),
	// whether runners get a capped disk at all
	"runner.namePrefix": ReloadProfile, "runner.resources.max.diskMB": ReloadProfile,
	// whether the profile uses the registry cache at all (its client is
	// fixed in the scaler)
	"runner.registries": ReloadProfile,
	// root, other services, or the privilege helper's policy
	"user": ReloadRestart, "network": ReloadRestart, "runner.network": ReloadRestart,
	"runner.allowedRuntimes": ReloadRestart, "runner.sandbox.host": ReloadRestart,
	"runner.registryMirror": ReloadRestart, "runner.dns.use": ReloadRestart,
	"runner.resources.min": ReloadRestart, "limits": ReloadRestart, "host": ReloadRestart,
	"registryCache": ReloadRestart, "dns": ReloadRestart, "logFormat": ReloadRestart,
	"metrics": ReloadRestart, "volumes": ReloadRestart,
	// a mounted managed image grows online in the running daemon (it keeps
	// CAP_SYS_ADMIN for a cloned volume); creating one, moving it or
	// switching preallocate is the root phase's (the other image keys)
	"volumes.*.source.clone.image.size": ReloadLive,
	// CLI/env only: changed only by a restart with other arguments; the
	// source's ref/path/url from a fetched document are handled by the
	// source itself (rfc GHA-029 §1, CFG-001 §6)
	"config": ReloadRestart,
}

// ReloadClass returns the reload class of a config key ("" = unknown key).
// Keys below an option (volumes.<name>.<field>) take the option's class;
// "volumes.*" in a prefix matches any volume name.
func ReloadClass(key string) string {
	best := ""
	class := ""
	k := key
	if rest, ok := strings.CutPrefix(key, "volumes."); ok {
		if _, field, ok := strings.Cut(rest, "."); ok {
			k = "volumes.*." + field
		}
	}
	for p, c := range reloadByPrefix {
		for _, cand := range []string{key, k} {
			if (cand == p || strings.HasPrefix(cand, p+".")) && len(p) > len(best) {
				best, class = p, c
			}
		}
	}
	return class
}

// reloadRule is the short per-option tag in help and the schema.
func (o option) reloadRule() string {
	switch ReloadClass(o.key) {
	case ReloadLive:
		return "{reload: applied live}"
	case ReloadProfile:
		return "{reload: restarts this profile's session}"
	}
	return "{reload: graceful daemon restart}"
}

// ReloadClassesHelp lists the keys per reload class (for -h).
func ReloadClassesHelp() string {
	by := map[string][]string{}
	for _, o := range options {
		c := ReloadClass(o.key)
		by[c] = append(by[c], o.key)
	}
	// volumes are a map, not options: name their classes once
	for _, k := range []string{"volumes.<name>.*", "volumes.<name>.source.clone.image.size"} {
		c := ReloadClass(strings.ReplaceAll(strings.TrimSuffix(k, ".*"), "<name>", "x"))
		by[c] = append(by[c], k)
	}
	var b strings.Builder
	b.WriteString(reloadIntroHelp)
	for _, c := range []string{ReloadLive, ReloadProfile, ReloadRestart} {
		keys := by[c]
		sort.Strings(keys)
		b.WriteString("    " + reloadTitles[c] + ":\n")
		b.WriteString(wrapKeys(keys))
	}
	return b.String()
}

var reloadTitles = map[string]string{
	ReloadLive:    "applied live (next decision / next runner; running runners keep theirs)",
	ReloadProfile: "restart only that profile's CI session and scaler (runners kept)",
	ReloadRestart: "graceful daemon restart (needs root or another service; busy runners kept)",
}

const reloadIntroHelp = `
Config reload (rfc GHA-029): the config is re-read every config.interval and
on SIGHUP (systemctl reload runbox), from config.src (git) or the local
-config file. A change takes effect without a restart where possible:
`
