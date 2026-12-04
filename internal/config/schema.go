package config

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/bigbadbyte/runbox/internal/clonevol"
)

// SchemaID is the $id of the generated schema.
const SchemaID = "https://github.com/bigbadbyte/runbox/config.schema.json"

// Schema returns the JSON Schema (draft 2020-12) for the YAML config file,
// generated from the option table. Commit it as config.schema.json; a test
// fails when the committed file drifts from the code.
func Schema() []byte {
	root := obj()
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	root["$id"] = SchemaID
	root["title"] = "runbox configuration"
	root["description"] = "Config file for runbox (formerly gha-scaleset; GitHub Actions runner scale sets on Docker + Sysbox). " +
		"Every key can also be set with --<dotted.key> on the CLI or RUNBOX_<KEY> in the environment " +
		"(precedence: defaults < file < env < flags). url and either app.* or token are required, but may come from flags/env."
	addOptions(root, func(o option) bool { return !o.cliOnlyKey }) // config.*: CLI/env only (rfc GHA-029)
	root["$defs"] = map[string]any{
		"profile": profileSchema(), "volume": volumeSchema(false), "extraVolume": volumeSchema(true),
		"profileVolume": nullable(volumeSchema(false)), "profileExtraVolume": nullable(volumeSchema(true)),
	}
	root["properties"].(map[string]any)["volumes"] = volumesSchema("")
	root["properties"].(map[string]any)["aux"] = auxSchema()
	// Note: "app needs clientID+installationID+privateKeyFile together" is NOT
	// expressed here: a file may legitimately set only part of app and inherit
	// the rest (aux from root, root from env/flags). The loader validates the
	// fully resolved profile instead.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep "<" and ">" readable in descriptions
	enc.SetIndent("", "  ")
	_ = enc.Encode(root)
	return buf.Bytes()
}

// addOptions puts every option for which keep is true into node, creating
// the section objects of dotted keys on the way.
func addOptions(node map[string]any, keep func(option) bool) {
	for _, o := range options {
		if !keep(o) {
			continue
		}
		parts := strings.Split(o.key, ".")
		n := node
		for _, p := range parts[:len(parts)-1] {
			props := n["properties"].(map[string]any)
			child, ok := props[p].(map[string]any)
			if !ok {
				child = obj()
				child["description"] = sectionDesc[p]
				props[p] = child
			}
			n = child
		}
		n["properties"].(map[string]any)[parts[len(parts)-1]] = o.schema()
	}
}

// profileSchema: every non-global key, all optional (inherits from the root).
func profileSchema() map[string]any {
	profile := obj()
	addOptions(profile, func(o option) bool { return !o.rootOnly })
	profile["properties"].(map[string]any)["volumes"] = volumesSchema("profile")
	// In a profile, an explicit null (`key: ~`) resets an inherited value to its
	// default ("don't inherit"), e.g. `app: ~` to switch to a token.
	nullable(profile)
	profile["description"] = "Overrides for one aux profile. Any key omitted is inherited from the root." +
		" An explicit null (key: ~) resets the inherited value instead, " +
		"e.g. app: ~ to use a token, labels: ~, volumes.<name>: ~ to drop a volume, volumes.<name>.<field>: ~."
	return profile
}

func auxSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"description": "Extra GitHub connections served by the same daemon (other orgs/repos/Apps/clients). " +
			"Each entry is a profile: one scale set + listener, with its values overriding the root for that profile only. " +
			"The root is the \"default\" profile (\"root\" in metrics; both names are reserved) and is active only when it has a url. " +
			"CLI: --aux.<profile>.<key>, env: RUNBOX_AUX_<PROFILE>_<KEY>. " +
			"Global keys (root only): see runbox -h, e.g. logLevel, metrics.*, runner.runtime, runner.network, registryCache.*, dns.*. Root values are absolute limits: " +
			"a profile may only lower maxRunners, runner.resources.max.*, runner.maxLifetime/idleTimeout and only raise " +
			"minRunners; all profiles together never exceed the root maxRunners, and the sum of profile minRunners must fit within it. " +
			"Profiles of different GitHub owners must not share volumes.shared.hostPath.",
		"propertyNames":        map[string]any{"pattern": profileNameRE.String(), "not": map[string]any{"enum": []any{DefaultProfile, RootMetricsName}}},
		"additionalProperties": map[string]any{"$ref": "#/$defs/profile"},
	}
}

var sectionDesc = map[string]string{
	"app":           "GitHub App credentials (recommended). Set all three, or use token instead.",
	"runner":        "How each per-job runner container is created.",
	"registryCache": "Registry cache (rfc GHA-006): caching pull-through for public and private images, one per host (root only). Runs as its own unprivileged service, runbox-registry-cache (runbox registry-cache); with storage.cap: hard on an ext4 image of exactly storage.limit. See examples/12-registry-cache.yaml.",
	"storage":       "Cache size bound.",
	"eviction":      "What the sweeper removes when the cache is above highWater.",
}

func volumeSchema(extra bool) map[string]any {
	v := obj()
	p := v["properties"].(map[string]any)
	p["hostPath"] = map[string]any{"type": "string", "pattern": "^(/.*)?$", "description": "Host path. Empty disables the volume."}
	p["mountPath"] = map[string]any{"type": "string", "pattern": "^/.+", "description": "Path inside the runner."}
	p["mode"] = map[string]any{"type": "string", "pattern": "^([0-7]|[-rwx]{1,3})$",
		"description": "Access: r, w, x letters or one octal digit (rwx/7, rx/5, r/4). Without w the mount is read-only, without x noexec. Read is required."}
	p["flags"] = map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": MountFlagNames()},
		"description": "Extra mount flags in the runner. Restricting (ro, noexec, nosuid, nodev): always allowed. Loosening (suid, dev): lift the nosuid,nodev default of managed and cloned volumes, need unsafe: true."}
	if extra {
		v["description"] = "Extra volume: a host path (dir, file, socket, device) bind-mounted as-is at container start (default mode rx), " +
			"or with source.clone a per-runner copy-on-write clone (no hostPath; mountPath required; default mode rwx; nosuid,nodev unless flags lift them)."
		p["mode"].(map[string]any)["default"] = "rx"
		p["unsafe"] = map[string]any{"type": "boolean", "default": false,
			"description": "Required to mount host paths that break isolation (docker/containerd sockets, /, /proc, /sys, /dev, /etc, /var/lib/docker, ...) and for loosening flags (suid, dev)."}
		p["maxSize"] = sizeSchema("Cloned volume only: per-runner limit, base + its own growth (quota on the clone). Empty = unlimited.")
		p["source"] = cloneSourceSchema()
		v["if"] = map[string]any{"required": []string{"hostPath"}, "properties": map[string]any{"hostPath": map[string]any{"minLength": 1}}}
		v["then"] = map[string]any{"required": []string{"mountPath"}}
	} else {
		v["description"] = "Managed volume (directory owned by uid 1001). Default mode rwx; nosuid,nodev always."
		p["mode"].(map[string]any)["default"] = "rwx"
	}
	return v
}

// volumesSchema builds the volumes map; defs selects "" (root) or "profile"
// (nullable entries and fields) variants of the volume definitions.
func volumesSchema(defs string) map[string]any {
	vol, extra := "#/$defs/volume", "#/$defs/extraVolume"
	if defs == "profile" {
		vol, extra = "#/$defs/profileVolume", "#/$defs/profileExtraVolume"
	}
	props := map[string]any{}
	desc := map[string]string{
		VolShared:   "Managed: one directory mounted into every runner of the profile (default /mnt/shared, $RUNNER_SHARED_DIR).",
		VolRepo:     "Managed: <hostPath>/<owner>/<repo>, attached per job when it starts (default /mnt/repo, $RUNNER_REPO_DIR).",
		VolWorkflow: "Managed: <hostPath>/<owner>/<repo>/<workflow file>, attached per job (default /mnt/workflow, $RUNNER_WORKFLOW_DIR).",
	}
	for _, n := range PredefinedVolumes {
		props[n] = map[string]any{"allOf": []any{map[string]any{"$ref": vol}}, "description": desc[n],
			"properties": map[string]any{"mountPath": map[string]any{"default": predefinedMount[n]}}}
	}
	return map[string]any{
		"type": "object",
		"description": "Named mounts. shared, repo and workflow are predefined, managed volumes; any other name is an extra volume: a host path (hostPath) or a cloned volume (source.clone). " +
			"Profiles inherit every volume and may override single fields or add volumes. CLI: --volumes.<name>.<field>, env: RUNBOX_VOLUMES_<NAME>_<FIELD>. " +
			"{profile: free override} {reload: graceful daemon restart}",
		"properties":           props,
		"propertyNames":        map[string]any{"pattern": volumeNameRE.String()},
		"additionalProperties": map[string]any{"$ref": extra},
	}
}

// cloneSourceSchema: source.clone of a cloned volume (rfc GHA-032).
func cloneSourceSchema() map[string]any {
	src, clone := obj(), obj()
	src["description"] = "Where the volume's data comes from: exactly one type. Unset: the directory hostPath. " +
		"clone: every runner gets a writable copy-on-write clone of a shared base at mountPath; selected finished jobs refresh the base (rfc GHA-032). " +
		"Nothing is specific to what the volume holds: mountPath /var/lib/docker makes it Docker's state."
	src["properties"].(map[string]any)["clone"] = clone
	src["required"] = []string{"clone"}
	c := clone["properties"].(map[string]any)
	clone["required"] = []string{"uri"}
	c["backend"] = map[string]any{"type": "string", "enum": clonevol.Names(), "default": "btrfs", "description": "Copy-on-write provider. " + cloneBackendSummary() + ". uri must be on that backend's file system (or use image)."}
	c["uri"] = map[string]any{"type": "string", "pattern": "^/.+", "description": "Host directory ON the backend's filesystem (btrfs: any directory on a btrfs mount; zfs: the mountpoint of a dataset), holding the base slots (active, latest, previous) and the live clones. Without image, it must already be on that filesystem (runbox creates none); with image.size the daemon mounts a btrfs image here. Empty base at first. Volumes with the same uri share one base."}
	c["maxSize"] = sizeSchema("A base never exceeds this: a larger prepared clone is not promoted (logged, counted). Smaller than the volume's maxSize. Empty = unlimited.")
	img := obj()
	img["description"] = "Daemon-managed btrfs image for hosts without a spare disk: at start (as root) the daemon creates a sparse image file, formats it btrfs and loop-mounts it at uri (direct I/O, discard=async so deleted clones free space in the file). Slower than a real disk; backend btrfs only. Off unless size is set."
	ip := img["properties"].(map[string]any)
	ip["size"] = sizeSchema("File system size, e.g. 200GiB (>= 1GiB, at least twice source.clone.maxSize). The file is sparse: it takes only what is written. Raising it grows the mounted image on config reload, without a restart; shrinking is refused.")
	ip["file"] = map[string]any{"type": "string", "pattern": "^/.+", "description": "Image file. Default: <uri>.img. Must not be inside uri."}
	ip["preallocate"] = map[string]any{"type": "boolean", "default": false, "description": "Reserve the whole size on disk up front (fallocate) instead of a sparse file. Recommended in production: the image can then never grow into the host file system."}
	c["image"] = img
	sp := obj()
	sp["description"] = "Free-space levels for every file system the volume can fill: the pool's, and for a sparse image also the host file system holding it. " +
		"Each a size (5GiB) or a percentage of that file system (20%); all counted on top of slack."
	spp := sp["properties"].(map[string]any)
	lvl := func(d string) map[string]any {
		return map[string]any{"type": "string", "pattern": "^(([0-9]+(\\.[0-9]+)?\\s*([KMGT]i?B?)?)|([0-9]+(\\.[0-9]+)?\\s*%))?$", "description": d}
	}
	spp["slack"] = lvl("Never used by runbox: room to log in and repair a full host. Default 1GiB.")
	spp["reserve"] = lvl("Below it no clone is made and nothing is promoted; profiles mounting the volume start no runner (jobs stay queued, queue_length reason space); resumes above 1.5 x. Default min(5GiB, 20%).")
	spp["warn"] = lvl("Below it: alarm only (log line, runbox_volume_fs_below{level=warn}). Default 20%.")
	c["space"] = sp
	c["refresh"] = refreshSchema()
	return src
}

func sizeSchema(desc string) map[string]any {
	return map[string]any{"type": "string", "pattern": "^([0-9]+(\\.[0-9]+)?\\s*([KMGT]i?B?)?)?$", "description": desc + " E.g. 80GiB."}
}

func refreshSchema() map[string]any {
	r := obj()
	r["description"] = "Which finished jobs may become the next base. A matching, finished runner's clone is prepared and staged as latest; " +
		"latest replaces active no sooner than interval. Without when the base is never refreshed."
	p := r["properties"].(map[string]any)
	p["interval"] = map[string]any{"type": "string", "default": DefaultRefreshInterval.String(), "description": "New data becomes visible no sooner than this (>= 1m)."}
	rule := obj()
	rule["description"] = "All set fields must match; rules are ORed. Facts come from the CI driver only, never from the job. Patterns are anchored regexps. refs/protectedRef cost one API lookup per finished job that the other fields matched; a failed lookup never promotes."
	rp := rule["properties"].(map[string]any)
	rp["repo"] = map[string]any{"type": "string", "description": "owner/repo pattern."}
	rp["workflows"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Workflow file patterns (e.g. build\\.ya?ml)."}
	rp["events"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Triggering events (push, schedule, ...). A fork PR is never push."}
	rp["result"] = map[string]any{"type": "string", "description": "Job result, e.g. succeeded."}
	rp["refs"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Git ref patterns, e.g. refs/heads/main, refs/tags/v.+. Read from the GitHub REST API at job end (GitHub App: Actions: Read). Fork and PR runs never match."}
	rp["protectedRef"] = map[string]any{"type": "boolean", "description": "true: the run's branch is protected (GitHub REST API at job end; GitHub App: Actions: Read and Contents: Read). Fork and PR runs never match."}
	rp["fork"] = map[string]any{"type": "boolean", "description": "false: only runs whose head is in the same repository (pull requests from branches of the repo, never from forks); true: only fork runs. Read from the GitHub REST API at job end (App: Actions: Read); an unknown head repository counts as a fork. Unset: rules with refs/protectedRef never match a fork run."}
	p["when"] = map[string]any{"type": "array", "items": rule}
	step := obj()
	sp := step["properties"].(map[string]any)
	sp["type"] = map[string]any{"type": "string", "enum": clonevol.StepNames(), "default": "files", "description": "Step type. " + prepareStepSummary() + "."}
	sp["delete"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "files: path patterns (relative to the volume) removed before promotion."}
	sp["uid"] = map[string]any{"type": "integer", "minimum": 0, "description": "owner: numeric user id every matching path gets."}
	sp["gid"] = map[string]any{"type": "integer", "minimum": 0, "description": "owner: numeric group id every matching path gets."}
	sp["paths"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "owner: only paths matching these patterns (anchored, relative to the volume); empty = everything."}
	p["prepare"] = map[string]any{"type": "array", "items": step, "description": "Applied in order to the finished clone before it is staged."}
	return r
}

// nullable lets every value in an object schema (recursively) be null, and the
// object itself too. Returns s for chaining.
func nullable(s map[string]any) map[string]any {
	if t, ok := s["type"].(string); ok {
		s["type"] = []any{t, "null"}
	}
	if props, ok := s["properties"].(map[string]any); ok {
		for _, v := range props {
			if m, ok := v.(map[string]any); ok {
				if _, typed := m["type"]; typed {
					nullable(m)
				} else if _, ok := m["allOf"]; ok { // volume entries: allOf $ref
					m["type"] = []any{"object", "null"}
				}
			}
		}
	}
	return s
}

func obj() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}}
}

func (o option) schema() map[string]any {
	s := kindSchemas[o.kind]()
	if o.kind != kRules {
		s["description"] = o.desc + " " + o.profileRule() + " " + o.reloadRule()
	}
	if o.def != "" {
		s["default"] = o.jsonDefault()
	}
	if e := o.choiceList(); len(e) > 0 {
		s["enum"] = e
	}
	if o.max != nil {
		s["maximum"] = *o.max
	}
	if o.min != nil {
		s["minimum"] = *o.min
	}
	for k, v := range keySchemas[o.key] {
		s[k] = v
	}
	return s
}

// kindSchemas: the JSON Schema of each option kind (a new kind = one entry).
var kindSchemas = map[kind]func() map[string]any{
	kString:   func() map[string]any { return map[string]any{"type": "string"} },
	kInt:      func() map[string]any { return map[string]any{"type": "integer"} },
	kNumber:   func() map[string]any { return map[string]any{"type": "number"} },
	kBool:     func() map[string]any { return map[string]any{"type": "boolean"} },
	kDuration: func() map[string]any { return map[string]any{"type": "string", "pattern": durationPattern} },
	kStringList: func() map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "uniqueItems": true}
	},
	kRules: rulesSchema,
}

var absPathPattern = map[string]any{"pattern": "^(/.*)?$"}

// keySchemas: extra constraints for single keys.
var keySchemas = map[string]map[string]any{
	"url":                   {"format": "uri", "pattern": "^https?://", "examples": []string{"https://github.com/bigbadbyte"}},
	"name":                  {"minLength": 1, "maxLength": 45},
	"app.privateKeyFile":    absPathPattern,
	"runner.registryMirror": {"pattern": "^(https?://.+)?$"},
	"registryCache.storage.limit": {
		"pattern":  `^([0-9]+(\.[0-9]+)?\s*(B|K|KB|KiB|M|MB|MiB|G|GB|GiB|T|TB|TiB)?)?$`,
		"examples": []string{"50GiB", "512MiB"},
	},
	"registryCache.control":       absPathPattern,
	"registryCache.dir":           absPathPattern,
	"registryCache.storage.image": absPathPattern,
}

func (o option) jsonDefault() any {
	c := &Config{}
	_ = o.set(c, o.def)
	switch o.kind {
	case kInt:
		var v int64
		_ = json.Unmarshal([]byte(o.def), &v)
		return v
	case kNumber:
		var v float64
		_ = json.Unmarshal([]byte(o.def), &v)
		return v
	case kStringList:
		if o.get(c) == "" {
			return []string{}
		}
		return strings.Split(o.get(c), ",")
	case kBool:
		return o.def == "true"
	}
	return o.def
}

// rulesSchema: registryCache.rules (rfc GHA-010); CLI/env take it as JSON.
func rulesSchema() map[string]any {
	dur := func(desc string) map[string]any {
		return map[string]any{"type": "string", "pattern": durationPattern, "description": desc}
	}
	ev := obj()
	ev["description"] = "Per-image eviction: a TTL or a pin (not both)."
	ep := ev["properties"].(map[string]any)
	ep["maxAge"] = dur("Evict this image this long after its last use (pull), e.g. 7d, 36h. Default: registryCache.eviction.maxAge.")
	ep["pin"] = map[string]any{"type": "boolean", "description": "Never evict: no TTL, not when the cache is full. The hard cap still holds (new images pass through uncached when pinned data fills the cache)."}
	r := obj()
	r["description"] = "Overrides for images whose \"<registry>/<repo>\" matches; unset keys keep the registryCache defaults."
	r["required"] = []string{"match"}
	rp := r["properties"].(map[string]any)
	rp["match"] = map[string]any{"type": "string", "minLength": 1, "description": "Go regexp on <registry>/<repo>, e.g. '^docker\\.io/library/(alpine|busybox)$' or '^ghcr\\.io/my-org/'."}
	rp["eviction"] = ev
	rp["staleOnError"] = map[string]any{"type": "boolean", "description": "Serve this image from cache while its registry is unreachable."}
	rp["staleMaxAge"] = dur("With staleOnError: only if the last successful upstream check is newer than this.")
	rp["upstreamTimeout"] = dur("Timeout of the upstream manifest check for this image (1s..10m).")
	rp["cache"] = map[string]any{"type": "boolean", "description": "false: pass through, never stored (access checks still apply)."}
	return map[string]any{
		"type":        "array",
		"description": "Per-image rules (rfc GHA-010), first match wins. Override eviction.maxAge (or pin), staleOnError, staleMaxAge, upstreamTimeout, or disable caching, for matching images. eviction.exclude entries act as leading pin rules. CLI/env: the same list as JSON. {global: root only}",
		"items":       r,
	}
}

// durationPattern: Go durations plus a leading days part ("7d", "1d12h", "36h").
const durationPattern = `^(([0-9]+(\.[0-9]+)?d)([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))*|([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$`

// cloneBackendSummary: "name: summary" of every registered clone backend.
func cloneBackendSummary() string {
	var parts []string
	for _, n := range clonevol.Names() {
		i, _ := clonevol.Lookup(n)
		parts = append(parts, n+": "+i.Summary)
	}
	return strings.Join(parts, "; ")
}

// prepareStepSummary lists the registered prepare step types for the schema.
func prepareStepSummary() string {
	var parts []string
	for _, n := range clonevol.StepNames() {
		i, _ := clonevol.LookupStep(n)
		parts = append(parts, n+": "+i.Summary)
	}
	return strings.Join(parts, "; ")
}
