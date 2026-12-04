package main

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/config"
)

// Config reload (rfc GHA-029 §2.1). The document (the -config file, or the
// git source of phase 3) is a CFG-001 Reloadable; on every change the
// existing resolver turns it into a config.Resolved, which is published as
// the effective tree into a CFG-001 Static. Consumers subscribe there.

// resolveDoc builds a Resolved from a document the way loadConfig does from
// the -config file: defaults < document < env < flags (aux and volume
// overrides from env/flags as at start).
type resolveDoc func(doc []byte) (*config.Resolved, error)

// reloader keeps the current Resolved and the effective tree in step with
// the document.
type reloader struct {
	doc       configuration.Configuration // the document (patches, nulls)
	effective *configuration.Static       // the resolved effective tree
	resolve   resolveDoc
	log       *slog.Logger
	obs       reloadObserver

	mu      sync.Mutex
	cur     *config.Resolved
	changed bool // the last load changed the document
}

// reloadObserver gets one call per reload attempt (metrics).
type reloadObserver interface {
	ConfigReload(result string)
}

type nopObserver struct{}

func (nopObserver) ConfigReload(string) {}

// newReloader starts from the Resolved the daemon already runs with.
func newReloader(doc configuration.Configuration, resolve resolveDoc, first *config.Resolved, log *slog.Logger) *reloader {
	r := &reloader{doc: doc, effective: configuration.NewStatic(first.Tree()), resolve: resolve, log: log, cur: first, obs: nopObserver{}}
	doc.OnChange([]string{configuration.AnyKey}, func(configuration.Change) { r.apply() })
	return r
}

// current returns the Resolved in effect.
func (r *reloader) current() *config.Resolved {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// load loads the document (on the interval, SIGHUP or a file change);
// apply runs from the document's OnChange when it changed.
func (r *reloader) load(ctx context.Context) error {
	r.mu.Lock()
	r.changed = false
	r.mu.Unlock()
	err := r.doc.Load(ctx)
	r.mu.Lock()
	changed := r.changed
	r.mu.Unlock()
	switch {
	case err != nil:
		r.obs.ConfigReload("error")
		r.log.Error("config reload: fetch failed; keeping the current config", "err", err)
	case !changed:
		r.obs.ConfigReload("unchanged")
	}
	return err
}

// apply re-resolves after a document change and publishes the result. A
// resolve error keeps the last good config (the existing cross-profile
// checks; rfc GHA-029 §2.1).
func (r *reloader) apply() {
	r.mu.Lock()
	r.changed = true
	r.mu.Unlock()
	doc, err := yamlOf(r.doc)
	if err == nil {
		var res *config.Resolved
		if res, err = r.resolve(doc); err == nil {
			r.publish(res)
			return
		}
	}
	r.obs.ConfigReload("invalid")
	r.log.Error("config reload: the new config does not resolve; keeping the current one", "err", err)
}

func (r *reloader) publish(res *config.Resolved) {
	old := r.effective.Snapshot()
	r.mu.Lock()
	r.cur = res
	r.mu.Unlock()
	r.effective.Replace(res.Tree())
	diff := configuration.Diff(old, r.effective.Snapshot(), config.IsSecretKey)
	if len(diff) == 0 {
		r.obs.ConfigReload("unchanged") // the document changed, the effective config didn't
		return
	}
	cls := classify(diff)
	r.obs.ConfigReload("applied")
	r.log.Info("config reloaded", "changes", len(diff), "classes", strings.Join(cls, ","), "diff", strings.Join(diff, "; "))
}

// classify: the reload classes of a diff ("key: a -> b" lines), sorted.
func classify(diff []string) []string {
	seen := map[string]bool{}
	for _, d := range diff {
		if c := reloadClassOf(diffKey(d)); c != "" {
			seen[c] = true
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// diffKey: the effective-tree key of a Diff line.
func diffKey(line string) string {
	k, _, _ := strings.Cut(strings.TrimLeft(line, "+-"), ":")
	return k
}

// reloadClassOf maps an effective-tree key to its option's reload class;
// adding or removing a whole profile is "topology".
func reloadClassOf(key string) string {
	k := key
	if rest, ok := strings.CutPrefix(k, "profiles."); ok {
		_, k, _ = strings.Cut(rest, ".")
	}
	if c := config.ReloadClass(k); c != "" {
		return c
	}
	if strings.HasPrefix(k, "global.") {
		return config.ReloadLive
	}
	return config.ReloadRestart
}

// yamlOf renders a configuration's whole tree as YAML (the resolver's input).
func yamlOf(c configuration.Reader) ([]byte, error) {
	v, ok := c.Value("")
	if !ok {
		return nil, nil
	}
	return yaml.Marshal(v)
}

// fileSource: the -config file as the document (no git source configured).
func fileSource(path string) configuration.Source {
	if path == "" {
		return emptySource{}
	}
	return configuration.FileSource{Path: path}
}

// emptySource: no -config (flags and env only): an empty document.
type emptySource struct{}

func (emptySource) Name() string { return "none" }
func (emptySource) Fetch(context.Context) ([]byte, string, error) {
	return nil, "empty", nil
}
