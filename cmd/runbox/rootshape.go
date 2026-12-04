package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/bigbadbyte/runbox/internal/config"
)

// rootShape (rfc GHA-029 §4): what the root phase, the privilege drop, the
// privilege helper and the daemon-wide services were built from. A reload
// whose rootShape differs can't be applied by the running (possibly
// dropped) process: it needs a graceful restart. Comparing what is
// DERIVED (firewall ports, slices, caps, helper use, service links, ...)
// catches every change reaching those parts, including ones made through
// a per-profile key (a new registry mirror port, the first host-runtime
// profile, a new volume path), which a per-key class can't see.
func rootShape(res *config.Resolved) string {
	var b strings.Builder
	w := func(k string, v any) { fmt.Fprintf(&b, "%s=%v\n", k, v) }
	w("user", res.User)
	w("network", value(res.Network))
	w("limits", value(res.Limits))
	w("host", value(res.Host))
	w("registryCache", value(res.RegistryCache))
	w("dns", value(res.DNS))
	w("logFormat", res.LogFormat)
	w("metrics", value(res.Metrics))
	w("hostPorts", fmt.Sprintf("%v", hostPorts(res, "")))
	w("slices", sortedMap(profileSlices(res)))
	w("volumeCaps", needsVolumeCaps(res))
	w("hostRuntime", usesHostRuntime(res))
	w("forwarder", anyForwarder(res))
	for _, p := range res.Profiles {
		w("profile."+p.ID+".network", p.Run.Network)
		w("profile."+p.ID+".allowedRuntimes", p.Run.AllowedRuntimes)
		w("profile."+p.ID+".hostSandbox", value(p.Run.Sandbox.Host))
		w("profile."+p.ID+".resourcesMin", value(p.Run.Resources.Min))
		w("profile."+p.ID+".limits", value(p.Limits))
		w("profile."+p.ID+".volumes", volumeShape(p))
	}
	return b.String()
}

// rootShapeChanged: the root-phase inputs that differ between a and b,
// ignoring profiles present on only one side (added/removed profiles are
// the supervisor's: start or stop) except where they change a derived
// daemon-wide value (ports, slices, caps, helper, forwarder).
func rootShapeChanged(a, b *config.Resolved) []string {
	both := map[string]bool{}
	for id := range profileIDs(a) {
		if profileIDs(b)[id] {
			both[id] = true
		}
	}
	la, lb := shapeLines(rootShape(a), both), shapeLines(rootShape(b), both)
	var out []string
	for k, v := range la {
		if lb[k] != v {
			out = append(out, k)
		}
	}
	for k := range lb {
		if _, ok := la[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func shapeLines(s string, keep map[string]bool) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		k, v, _ := strings.Cut(l, "=")
		if rest, ok := strings.CutPrefix(k, "profile."); ok {
			id, _, _ := strings.Cut(rest, ".")
			if !keep[id] {
				continue
			}
		}
		out[k] = v
	}
	return out
}

// value renders v by value (JSON follows pointers, so two equal configs
// read twice compare equal; %+v would print pointer addresses: found on
// the 0.19.0 prod deploy, registryCache.rules made every reload restart).
func value(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return string(b)
}

func sortedMap(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + ":" + m[k] + ",")
	}
	return b.String()
}

func volumeShape(p config.Profile) string {
	names := make([]string, 0, len(p.Volumes))
	for n := range p.Volumes {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s:%s;", n, value(shapeOfVolume(p.Volumes[n])))
	}
	return b.String()
}

// shapeOfVolume: a volume as the root phase sees it. A cloned volume's
// managed image size is applied live (growCloneImages), so it is not part
// of the shape; whether there is an image at all, and where, is.
func shapeOfVolume(v config.Volume) config.Volume {
	c := v.Source.Clone
	if c == nil || !c.Managed() {
		return v
	}
	cp := *c
	cp.Image.Size = "managed"
	v.Source.Clone = &cp
	return v
}
