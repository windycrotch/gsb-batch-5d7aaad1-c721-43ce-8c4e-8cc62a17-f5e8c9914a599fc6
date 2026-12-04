package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bigbadbyte/runbox/internal/configuration"

	"github.com/bigbadbyte/runbox/internal/config"
)

// rfc GHA-029 phase 2: the -config file as the document; a change is
// re-resolved and published as the effective tree.

type obsCount struct {
	mu sync.Mutex
	n  map[string]int
}

func (o *obsCount) ConfigReload(r string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.n == nil {
		o.n = map[string]int{}
	}
	o.n[r]++
}

func (o *obsCount) get(r string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n[r]
}

// resolveBytes: the same pipeline as the daemon, from a document.
func resolveBytes(t *testing.T) resolveDoc {
	t.Helper()
	return func(doc []byte) (*config.Resolved, error) {
		c := config.Default()
		if err := config.LoadBytes(c, doc, "doc"); err != nil {
			return nil, err
		}
		return config.ResolveFor(config.CapabilitiesFor("linux"), c, nil, nil)
	}
}

func reloadFixture(t *testing.T, body string) (*reloader, string, *obsCount) {
	t.Helper()
	key := writeTestKey(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(b string) { _ = os.WriteFile(path, []byte(strings.ReplaceAll(b, "KEY", key)), 0o600) }
	write(body)
	doc := configuration.NewReloadable(configuration.WithWholeSource(fileSource(path)))
	if err := doc.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := yamlOf(doc)
	first, err := resolveBytes(t)(b)
	if err != nil {
		t.Fatal(err)
	}
	r := newReloader(doc, resolveBytes(t), first, discard())
	obs := &obsCount{}
	r.obs = obs
	t.Cleanup(func() {})
	return r, path, obs
}

const reloadBase = "url: https://github.com/x\nname: ci\napp: {clientID: Iv1, installationID: 1, privateKeyFile: KEY}\nmaxRunners: 2\n"

func rewrite(t *testing.T, path, body string) {
	t.Helper()
	b, _ := os.ReadFile(path)
	key := ""
	if i := strings.Index(string(b), "privateKeyFile: "); i >= 0 {
		key = strings.TrimSuffix(strings.Fields(string(b)[i+len("privateKeyFile: "):])[0], "}")
	}
	_ = os.WriteFile(path, []byte(strings.ReplaceAll(body, "KEY", key)), 0o600)
}

func TestReloadAppliesAndPublishes(t *testing.T) {
	r, path, obs := reloadFixture(t, reloadBase)
	var keys []string
	r.effective.OnChange([]string{"profiles.*.maxRunners"}, func(c configuration.Change) { keys = c.Keys })
	rewrite(t, path, strings.Replace(reloadBase, "maxRunners: 2", "maxRunners: 5", 1))
	if err := r.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.current().Profiles[0].MaxRunners != 5 || len(keys) != 1 || keys[0] != "profiles.default.maxRunners" {
		t.Fatalf("applied: max=%d keys=%v", r.current().Profiles[0].MaxRunners, keys)
	}
	if obs.get("applied") != 1 {
		t.Fatalf("observer: %+v", obs.n)
	}
	// unchanged file: nothing
	if err := r.load(context.Background()); err != nil || obs.get("unchanged") != 1 {
		t.Fatalf("unchanged: %v %+v", err, obs.n)
	}
}

// A document that doesn't resolve (e.g. min > max) keeps the last good one.
func TestReloadInvalidKeepsCurrent(t *testing.T) {
	r, path, obs := reloadFixture(t, reloadBase)
	rewrite(t, path, reloadBase+"minRunners: 9\n")
	_ = r.load(context.Background())
	if r.current().Profiles[0].MaxRunners != 2 || obs.get("invalid") != 1 {
		t.Fatalf("invalid applied: %+v", obs.n)
	}
	if r.effective.Get("profiles.default.minRunners") != "0" {
		t.Fatal("effective tree changed by an invalid document")
	}
}

// Fetch error (file gone): current config kept, error counted.
func TestReloadFetchErrorKeepsCurrent(t *testing.T) {
	r, path, obs := reloadFixture(t, reloadBase)
	_ = os.Remove(path)
	if err := r.load(context.Background()); err == nil || obs.get("error") != 1 {
		t.Fatalf("fetch error: %v %+v", err, obs.n)
	}
	if r.current().Profiles[0].MaxRunners != 2 {
		t.Fatal("kept")
	}
}

func TestClassify(t *testing.T) {
	got := classify([]string{"profiles.a.maxRunners: 1 -> 2", "+profiles.a.labels: [x]", "-user: x", "global.maxRunners: 1 -> 2"})
	if strings.Join(got, ",") != "live,profile,restart" {
		t.Fatal(got)
	}
	if reloadClassOf("profiles.a.volumes.shared.hostPath") != config.ReloadRestart {
		t.Fatal("volumes")
	}
	if diffKey("+a.b: x") != "a.b" || diffKey("a.b: 1 -> 2") != "a.b" {
		t.Fatal("diffKey")
	}
}

func TestEmptySource(t *testing.T) {
	s := fileSource("")
	if b, v, err := s.Fetch(context.Background()); err != nil || len(b) != 0 || v == "" || s.Name() != "none" {
		t.Fatal(b, v, err)
	}
	if _, ok := fileSource("/x").(configuration.FileSource); !ok {
		t.Fatal("file source")
	}
}

// The config file's `key: ~` keeps its meaning (aux: reset an inherited
// value; root: the default) through the reload layer (rfc GHA-029 §7:
// gha-scaleset documents are whole documents, not patches).
func TestReloadKeepsNullSemantics(t *testing.T) {
	r, path, _ := reloadFixture(t, reloadBase+"labels: [a, b]\n")
	rewrite(t, path, reloadBase+"labels: [a, b]\naux:\n  t:\n    name: t\n    app: ~\n    token: tok\n    labels: ~\n")
	if err := r.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	var aux *config.Profile
	for _, p := range r.current().Profiles {
		if p.ID == "t" {
			aux = &p
		}
	}
	if aux == nil || aux.App.ClientID != "" || aux.Token != "tok" || len(aux.Labels) != 0 {
		t.Fatalf("aux nulls lost: %+v", aux)
	}
	// a key removed from the file falls back to its default (whole document)
	rewrite(t, path, reloadBase)
	_ = r.load(context.Background())
	if l := r.current().Profiles[0].Labels; len(l) != 3 || l[0] != "self-hosted" {
		t.Fatalf("removed key -> default: %v", l)
	}
}
