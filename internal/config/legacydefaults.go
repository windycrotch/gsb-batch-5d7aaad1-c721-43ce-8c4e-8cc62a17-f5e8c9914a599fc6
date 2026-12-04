package config

import (
	"strings"

	"github.com/bigbadbyte/runbox/internal/hostpaths"
)

// Defaults renamed in 1.0.0 (rfc RBX-001) whose old value names live state
// on a host upgraded from 0.2x: the Docker network holding running runners
// and its subnet, the host runners' roots, the registry cache's data, the
// side services' sockets (their units' RuntimeDirectory). On such a host the
// default stays the old value until deploy/migrate-1.0.0.sh moves it; an
// explicit setting always wins (file, env and flags overlay the defaults).
var legacyDefaults = map[string]struct{ legacy, probe string }{
	// a Docker network, not a path: probed by the 0.2x daemon's state dir
	// (every 0.2x install has it; the network was created by that daemon)
	"runner.network":          {"gha-ci", "/var/lib/gha-scaleset"},
	"runner.sandbox.host.dir": {"/var/lib/gha-host-runners", ""},
	"registryCache.dir":       {"/srv/gha/registry-cache", ""},
	"dns.control":             {"/run/gha-dns/control.sock", "/run/gha-dns"},
	"registryCache.control":   {"/run/gha-registry-cache/control.sock", "/run/gha-registry-cache"},
}

// legacyPath decides between a renamed default and its 0.2x value (tests
// replace it).
var legacyPath = hostpaths.Host.LegacyDefault

func legacyDefault(key, def string) string {
	l, ok := legacyDefaults[key]
	if !ok {
		return def
	}
	cur, old := def, l.legacy
	switch {
	case key == "runner.network":
		cur, old = "/var/lib/runbox", l.probe
	case l.probe != "": // a socket: probe its directory
		cur, old = cur[:strings.LastIndex(cur, "/")], l.probe
	}
	if _, used := legacyPath(cur, old); used {
		return l.legacy
	}
	return def
}
