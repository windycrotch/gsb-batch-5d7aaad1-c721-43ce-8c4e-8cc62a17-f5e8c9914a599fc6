package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const cloneVol = `volumes:
  dockerdata:
    mountPath: /var/lib/docker
    maxSize: 80GiB
    source:
      clone:
        uri: /srv/gha/docker
        maxSize: 50GiB
        refresh:
          when:
            - {repo: 'bigbadbyte/arx-.*', workflows: ['build\.ya?ml'], events: [push], result: succeeded}
          prepare:
            - {delete: ['tmp/.*']}
`

func TestCloneVolumeDefaults(t *testing.T) {
	path := write(t, volBase+cloneVol)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cl := c.Volumes.Clones()
	if len(cl) != 1 || cl[0].Name != "dockerdata" {
		t.Fatalf("clones: %+v", cl)
	}
	cs := cl[0].Source.Clone
	if cs.Backend != "btrfs" || cs.URI != "/srv/gha/docker" || cs.Refresh.Interval.Duration != 10*time.Minute {
		t.Fatalf("defaults: %+v", cs)
	}
	if v := cl[0].Volume; v.MountPath != "/var/lib/docker" || v.Mode != "rwx" || v.MaxSize != "80GiB" {
		t.Fatalf("volume: %+v", v)
	}
	if cs.Refresh.Prepare[0].Type != "files" {
		t.Fatalf("prepare type default: %+v", cs.Refresh.Prepare)
	}
	if len(c.Volumes.Extra()) != 0 {
		t.Fatal("a cloned volume is not an extra directory volume")
	}
	if !strings.Contains(Dump(mustResolve(t, path)), "volumes.dockerdata.source.clone.uri=/srv/gha/docker") {
		t.Fatal("-print-config shows the clone source")
	}
}

// An owner step loads with its ids; old configs (files without a type) keep
// loading unchanged.
func TestClonePrepareOwner(t *testing.T) {
	c, err := Load(write(t, volBase+`volumes:
  work:
    mountPath: /home/runner/_work
    source:
      clone:
        uri: /srv/gha/work
        refresh:
          when: [{repo: 'org/app', result: success}]
          prepare:
            - {delete: ['_temp/.*']}
            - {type: owner, uid: 1001, gid: 1001}
`))
	if err != nil {
		t.Fatal(err)
	}
	ps := c.Volumes.Clones()[0].Source.Clone.Refresh.Prepare
	if len(ps) != 2 || ps[0].Type != "files" || ps[1].Type != "owner" {
		t.Fatalf("%+v", ps)
	}
	if s := ps[1].Spec(); s.UID != 1001 || s.GID != 1001 || len(s.Paths) != 0 {
		t.Fatalf("spec: %+v", s)
	}
	if s := (PrepareStep{Type: "owner"}).Spec(); s.UID != -1 || s.GID != -1 {
		t.Fatalf("unset ids are -1: %+v", s)
	}
}

func TestCloneVolumeValidation(t *testing.T) {
	v := func(body string) string { return `volumes: {d: {mountPath: /var/lib/docker, ` + body + `}}` }
	for name, tc := range map[string]struct{ yaml, want string }{
		"hostPath + clone":  {v(`hostPath: /srv/d, source: {clone: {uri: /srv/c}}`), "exclusive"},
		"no mountPath":      {`volumes: {d: {source: {clone: {uri: /srv/c}}}}`, "mountPath: an absolute path"},
		"relative uri":      {v(`source: {clone: {uri: srv/c}}`), "absolute host directory"},
		"system uri":        {v(`source: {clone: {uri: /var/lib/docker}}`), "not allowed"},
		"backend":           {v(`source: {clone: {uri: /srv/c, backend: ext4}}`), "backend"},
		"sizes":             {v(`maxSize: 10GiB, source: {clone: {uri: /srv/c, maxSize: 20GiB}}`), "must be smaller"},
		"bad size":          {v(`maxSize: lots, source: {clone: {uri: /srv/c}}`), "maxSize"},
		"interval":          {v(`source: {clone: {uri: /srv/c, refresh: {interval: 10s}}}`), "at least 1m"},
		"empty rule":        {v(`source: {clone: {uri: /srv/c, refresh: {when: [{}]}}}`), "would match every job"},
		"bad result":        {v(`source: {clone: {uri: /srv/c, refresh: {when: [{result: greenish}]}}}`), "not a job result"},
		"bad ref regexp":    {v(`source: {clone: {uri: /srv/c, refresh: {when: [{refs: ["refs/heads/("]}]}}}`), "missing closing"},
		"bad regexp":        {v(`source: {clone: {uri: /srv/c, refresh: {when: [{repo: "("}]}}}`), "missing closing"},
		"prepare type":      {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: docker}]}}}`), "not one of [files owner]"},
		"prepare empty":     {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: files}]}}}`), "at least one path"},
		"owner no ids":      {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: owner}]}}}`), "needs uid and gid"},
		"owner negative":    {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: owner, uid: -1, gid: 0}]}}}`), "numeric ids >= 0"},
		"owner bad paths":   {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: owner, uid: 1, gid: 1, paths: ["("]}]}}}`), "missing closing"},
		"field of other":    {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: files, delete: [x], uid: 1}]}}}`), "uid: not a field of type files"},
		"delete on owner":   {v(`source: {clone: {uri: /srv/c, refresh: {prepare: [{type: owner, uid: 1, gid: 1, delete: [x]}]}}}`), "delete: not a field of type owner"},
		"predefined name":   {`volumes: {shared: {source: {clone: {uri: /srv/c}}}}`, "predefined volumes are directories"},
		"maxSize on dir":    {`volumes: {tools: {hostPath: /opt/t, mountPath: /opt/t, maxSize: 1GiB}}`, "only for a cloned volume"},
		"overlapping hosts": {`volumes: {shared: {hostPath: /srv/gha}, d: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/gha/docker}}}}`, "must not contain each other"},
		"same mountPath":    {`volumes: {a: {mountPath: /data, source: {clone: {uri: /srv/a}}}, b: {mountPath: /data/x, source: {clone: {uri: /srv/b}}}}`, "must not contain each other"},
	} {
		_, err := Load(write(t, volBase+tc.yaml+"\n"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// Any number of cloned volumes, any names and paths; nothing special about
// /var/lib/docker except the runner disk cap's own mounts.
func TestSeveralClonedVolumes(t *testing.T) {
	c, err := Load(write(t, volBase+`volumes:
  dockerdata: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/gha/docker}}}
  toolcache: {mountPath: /opt/hostedtoolcache, mode: rx, source: {clone: {uri: /srv/gha/tools}}}
`))
	if err != nil {
		t.Fatal(err)
	}
	cl := c.Volumes.Clones()
	if len(cl) != 2 || cl[0].Name != "dockerdata" || cl[1].Name != "toolcache" || cl[1].Mode != "rx" {
		t.Fatalf("%+v", cl)
	}
	_, err = Load(write(t, volBase+`runner: {resources: {max: {diskMB: 20480}}}
volumes: {toolcache: {mountPath: /opt/hostedtoolcache, source: {clone: {uri: /srv/gha/tools}}}}
`))
	if err != nil {
		t.Fatalf("a clone elsewhere coexists with the disk cap: %v", err)
	}
	_, err = Load(write(t, volBase+`runner: {resources: {max: {diskMB: 20480}}}
volumes: {dockerdata: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/gha/docker}}}}
`))
	if err == nil || !strings.Contains(err.Error(), "collide") {
		t.Fatalf("clone where the disk cap mounts: %v", err)
	}
}

func TestResultAliases(t *testing.T) {
	for in, want := range map[string]string{"success": "success", "Succeeded": "success", "successful": "success", "ok": "success",
		"failed": "failure", "FAIL": "failure", "failing": "failure", "canceled": "cancelled", "skipped": "skipped", "green": ""} {
		if got := NormalizeResult(in); got != want {
			t.Errorf("%s -> %q, want %q", in, got, want)
		}
	}
	r := RefreshRule{Repo: "o/r", Result: "success"}
	if !r.Matches("o/r", "", "", "succeeded") || r.Matches("o/r", "", "", "failed") {
		t.Fatal("success matches GitHub's succeeded, not failed")
	}
}

func TestVolumeFlags(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown":       {`volumes: {tools: {hostPath: /opt/t, mountPath: /opt/t, flags: [exec]}}`, "is not one of"},
		"loosen":        {`volumes: {d: {mountPath: /var/lib/docker, flags: [suid], source: {clone: {uri: /srv/c}}}}`, "unsafe: true"},
		"contradiction": {`volumes: {d: {mountPath: /var/lib/docker, unsafe: true, flags: [suid, nosuid], source: {clone: {uri: /srv/c}}}}`, "contradicts"},
	} {
		_, err := Load(write(t, volBase+tc.yaml+"\n"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	ok := Volume{Mode: "rwx", Flags: []string{"suid"}, Unsafe: true}
	if o, _ := ok.Mount(true); o.NoSuid || !o.NoDev || o.NoExec || o.ReadOnly {
		t.Fatalf("suid lifts nosuid only: %+v", o)
	}
	if o, _ := (Volume{Mode: "rwx", Flags: []string{"noexec", "ro"}}).Mount(false); !o.NoExec || !o.ReadOnly || o.NoSuid {
		t.Fatalf("restricting flags on an extra volume: %+v", o)
	}
	if o, _ := (Volume{Mode: "rx"}).Mount(true); !o.ReadOnly || !o.NoSuid || !o.NoDev || o.NoExec {
		t.Fatalf("managed defaults: %+v", o)
	}
	if _, err := (Volume{Mode: "zz"}).Mount(true); err == nil {
		t.Fatal("bad mode")
	}
}

func TestCloneReloadClassAnyName(t *testing.T) {
	if ReloadClass("volumes.toolcache.source.clone.image.size") != ReloadLive || ReloadClass("volumes.toolcache.source.clone.uri") != ReloadRestart {
		t.Fatal("image.size is live for any volume name, other clone keys restart")
	}
}

func TestRefreshRuleMatches(t *testing.T) {
	r := RefreshRule{Repo: "bigbadbyte/arx-.*", Workflows: []string{`build\.ya?ml`}, Events: []string{"push"}, Result: "succeeded"}
	if !r.Matches("bigbadbyte/arx-nodes", "build.yml", "push", "succeeded") {
		t.Fatal("all fields match")
	}
	for _, f := range [][4]string{
		{"bigbadbyte/other", "build.yml", "push", "succeeded"},
		{"evil/bigbadbyte/arx-nodes", "build.yml", "push", "succeeded"}, // anchored
		{"bigbadbyte/arx-nodes", "build.yml.bak", "push", "succeeded"},  // anchored
		{"bigbadbyte/arx-nodes", "build.yml", "pull_request", "succeeded"},
		{"bigbadbyte/arx-nodes", "build.yml", "push", "failed"},
	} {
		if r.Matches(f[0], f[1], f[2], f[3]) {
			t.Errorf("must not match %v", f)
		}
	}
	if !(RefreshRule{Events: []string{"push"}}).Matches("any/repo", "any.yml", "push", "failed") {
		t.Fatal("unset fields match anything")
	}
}

// A profile inherits the root's cloned volume and may override one field;
// its copy is independent (no shared slices).
func TestCloneVolumeProfiles(t *testing.T) {
	r := mustResolve(t, write(t, volBase+cloneVol+`aux:
  big:
    url: https://github.com/bigbadbyte
    name: big
    volumes:
      dockerdata: {maxSize: 120GiB}
`))
	var def, big VolumesConfig
	for _, p := range r.Profiles {
		switch p.ID {
		case DefaultProfile:
			def = p.Volumes
		case "big":
			big = p.Volumes
		}
	}
	bv := big.Get("dockerdata")
	if bv.MaxSize != "120GiB" || bv.Source.Clone == nil || bv.Source.Clone.URI != "/srv/gha/docker" || bv.MountPath != "/var/lib/docker" {
		t.Fatalf("profile: %+v", bv)
	}
	bv.Source.Clone.Refresh.When[0].Repo = "changed"
	if def.Get("dockerdata").Source.Clone.Refresh.When[0].Repo == "changed" {
		t.Fatal("profiles must not share the root's rules")
	}
}

// mustResolve resolves the file c was loaded from (Load finalizes, which
// resolve does itself).
func mustResolve(t *testing.T, path string) *Resolved {
	t.Helper()
	c := Default()
	if err := LoadFile(c, path); err != nil {
		t.Fatal(err)
	}
	r, err := ResolveFor(CapabilitiesFor("linux"), c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCloneVolumeExclusions(t *testing.T) {
	_, err := Load(write(t, volBase+cloneVol+"runner: {resources: {max: {diskMB: 10000}}}\n"))
	if err == nil || !strings.Contains(err.Error(), "collide") {
		t.Fatalf("clone + disk cap: %v", err)
	}
}

// refs/protectedRef: anchored ref patterns, protected flag; fork runs never
// match a rule on refs.
func TestRefreshRuleRefs(t *testing.T) {
	yes := true
	r := RefreshRule{Repo: "org/app", Refs: []string{`refs/heads/(main|release/.+)`}, ProtectedRef: &yes}
	if !r.NeedsRef() || (RefreshRule{Repo: "x"}).NeedsRef() {
		t.Fatal("NeedsRef")
	}
	for _, c := range []struct {
		ref       string
		prot, frk bool
		want      bool
	}{
		{"refs/heads/main", true, false, true},
		{"refs/heads/release/1.2", true, false, true},
		{"refs/heads/main", false, false, false},       // not protected
		{"refs/heads/maintenance", true, false, false}, // anchored
		{"refs/heads/main", true, true, false},         // fork
		{"refs/tags/v1", true, false, false},
	} {
		if got := r.MatchesRef(c.ref, c.prot, c.frk); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
	if (RefreshRule{Repo: "org/app"}).MatchesRef("", false, true) != true {
		t.Fatal("a rule without ref fields ignores the ref facts")
	}
	_, err := Load(write(t, volBase+`volumes: {d: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/c, refresh: {when: [{refs: ['refs/heads/main'], protectedRef: true}]}}}}}
`))
	if err != nil {
		t.Fatalf("refs and protectedRef are valid: %v", err)
	}
}

func TestCloneImageConfig(t *testing.T) {
	ok := volBase + `volumes: {d: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/gha/docker, maxSize: 20GiB, image: {size: 100GiB}}}}}
`
	r, err := Load(write(t, ok))
	if err != nil {
		t.Fatal(err)
	}
	cs := r.Volumes.Get("d").Source.Clone
	if !cs.Managed() || cs.ImageFile() != "/srv/gha/docker.img" {
		t.Fatalf("managed=%v file=%s", cs.Managed(), cs.ImageFile())
	}
	if (&CloneSource{URI: "/x"}).Managed() || (*CloneSource)(nil).Managed() {
		t.Fatal("no size: not managed")
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"too small":     {`{uri: /srv/c, image: {size: 512MiB}}`, "at least 1GiB"},
		"bad size":      {`{uri: /srv/c, image: {size: lots}}`, "image.size"},
		"zfs":           {`{backend: zfs, uri: /srv/c, image: {size: 10GiB}}`, "backend zfs has no managed image"},
		"inside uri":    {`{uri: /srv/c, image: {size: 10GiB, file: /srv/c/x.img}}`, "inside uri"},
		"relative":      {`{uri: /srv/c, image: {size: 10GiB, file: x.img}}`, "absolute path"},
		"file w/o size": {`{uri: /srv/c, image: {file: /srv/x.img}}`, "need image.size"},
		"base too big":  {`{uri: /srv/c, maxSize: 60GiB, image: {size: 100GiB}}`, "at most half"},
	} {
		_, err := Load(write(t, volBase+"volumes: {d: {mountPath: /var/lib/docker, source: {clone: "+c.yaml+"}}}\n"))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The -h snippet for the cloned volume is real config: it validates
// against the schema and loads (help can't drift from the model).
func TestVolumesHelpCloneSnippetLoads(t *testing.T) {
	h := VolumesHelp()
	start := strings.Index(h, "    dockerdata:\n")
	if start >= 0 { // the snippet is indented under volumes:
		start = strings.LastIndex(h[:start+1], "\n") + 1
	}
	end := strings.Index(h, "  Without image,")
	if start < 0 || end < start {
		t.Fatal("clone snippet not found in VolumesHelp")
	}
	var lines []string
	for _, l := range strings.Split(h[start:end], "\n") {
		lines = append(lines, strings.TrimPrefix(l, "  "))
	}
	doc := "volumes:\n" + strings.Join(lines, "\n")
	p := filepath.Join(t.TempDir(), "help.yaml")
	base := strings.Replace(volBase, "privateKeyFile: KEY", "privateKeyFile: /etc/gha-scaleset/app.pem", 1)
	if err := os.WriteFile(p, []byte(base+doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := compileSchema(t).Validate(yamlToJSONValue(t, p)); err != nil {
		t.Fatalf("schema: %v\n%s", err, doc)
	}
	if _, err := Load(write(t, volBase+doc)); err != nil {
		t.Fatalf("load: %v\n%s", err, doc)
	}
}

// The RFC's own config shape (explicit ^...$ anchors) still matches: the
// implicit anchoring wraps patterns, it doesn't double them up wrongly.
func TestRefreshRuleExplicitAnchors(t *testing.T) {
	r := RefreshRule{Repo: "^bigbadbyte/arx-nodes-monorepo$", Workflows: []string{`^build\.ya?ml$`}, Refs: []string{"^refs/heads/main$"}}
	if !r.Matches("bigbadbyte/arx-nodes-monorepo", "build.yml", "push", "succeeded") || !r.MatchesRef("refs/heads/main", false, false) {
		t.Fatal("explicit anchors")
	}
	if r.Matches("bigbadbyte/arx-nodes-monorepo2", "build.yml", "", "") {
		t.Fatal("still anchored")
	}
}

// fork: false admits same-repo runs (incl. pull requests from branches of
// the repo) and never fork runs; unset keeps "a ref rule never matches a
// fork run".
func TestRefreshRuleFork(t *testing.T) {
	no, yes := false, true
	sameRepo := RefreshRule{Repo: "org/app", Events: []string{"pull_request"}, Fork: &no}
	if !sameRepo.NeedsRef() {
		t.Fatal("fork needs the run lookup")
	}
	if !sameRepo.MatchesRef("", false, false) || sameRepo.MatchesRef("", false, true) {
		t.Fatal("fork: false = same repo only")
	}
	if !(RefreshRule{Fork: &yes}).MatchesRef("", false, true) || (RefreshRule{Fork: &yes}).MatchesRef("", false, false) {
		t.Fatal("fork: true = forks only")
	}
	if (RefreshRule{Refs: []string{".*"}}).MatchesRef("refs/heads/x", false, true) {
		t.Fatal("without fork, a ref rule never matches a fork run")
	}
	if _, err := Load(write(t, volBase+`volumes: {d: {mountPath: /var/lib/docker, source: {clone: {uri: /srv/c, refresh: {when: [{fork: false}]}}}}}
`)); err != nil {
		t.Fatalf("fork alone is a rule: %v", err)
	}
}
