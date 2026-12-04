package docker

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

func TestLabelNames(t *testing.T) {
	if LabelManaged != "io.github.bigbadbyte.runbox.managed" || legacyKey(LabelManaged) != "io.bbb.gha-scaleset.managed" {
		t.Fatalf("%s / %s", LabelManaged, legacyKey(LabelManaged))
	}
	if legacyKey("other") != "other" {
		t.Fatal("non-runbox keys have no legacy name")
	}
}

func TestLabelReadsNewThenLegacy(t *testing.T) {
	l := map[string]string{"io.bbb.gha-scaleset.owner": "old/ci"}
	if got := label(l, LabelOwner); got != "old/ci" {
		t.Fatalf("legacy only: %q", got)
	}
	l[LabelOwner] = "new/ci"
	if got := label(l, LabelOwner); got != "new/ci" {
		t.Fatalf("both: %q", got)
	}
}

func TestContainerConfigWritesBothLabelNames(t *testing.T) {
	cfg := containerConfig(runtime.RunnerSpec{Name: "rbx-ci-1", Owner: "default/ci", Profile: "default", ScaleSet: "ci",
		RegistryCache: runtime.CacheSpec{Token: "tok"}})
	for _, k := range []string{"managed", "owner", "profile", "scaleset", "runner", "registry-cache-token"} {
		n, o := "io.github.bigbadbyte.runbox."+k, "io.bbb.gha-scaleset."+k
		if cfg.Labels[n] == "" || cfg.Labels[n] != cfg.Labels[o] {
			t.Errorf("%s=%q %s=%q", n, cfg.Labels[n], o, cfg.Labels[o])
		}
	}
}

// List finds runners started by 0.2x (legacy labels only) and by 1.x (both),
// once each, querying both managed labels.
func TestListAdoptsLegacyAndCurrentRunners(t *testing.T) {
	e, d := newFakeEngine(t)
	var queries []string
	e.on("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		f, _ := filters.FromJSON(r.URL.Query().Get("filters"))
		q := strings.Join(f.Get("label"), ",")
		queries = append(queries, q)
		both := container.Summary{ID: "new", State: "running", Labels: map[string]string{
			LabelManaged: "true", LabelOwner: "default/ci", LabelRunner: "rbx-ci-1",
			legacyKey(LabelManaged): "true", legacyKey(LabelOwner): "default/ci", legacyKey(LabelRunner): "rbx-ci-1"}}
		old := container.Summary{ID: "old", State: "running", Labels: map[string]string{
			legacyKey(LabelManaged): "true", legacyKey(LabelOwner): "default/ci", legacyKey(LabelRunner): "gha-ci-1",
			legacyKey(LabelCacheToken): "t0"}}
		if q == LabelManaged+"=true" {
			writeJSON(w, http.StatusOK, []container.Summary{both})
		} else {
			writeJSON(w, http.StatusOK, []container.Summary{both, old})
		}
	})
	cs, err := d.List(context.Background(), "default/ci")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(queries)
	if strings.Join(queries, " ") != legacyKey(LabelManaged)+"=true "+LabelManaged+"=true" {
		t.Fatalf("queries %q", queries)
	}
	if len(cs) != 2 || cs[0].Name != "rbx-ci-1" || cs[1].Name != "gha-ci-1" || cs[1].CacheToken != "t0" {
		t.Fatalf("got %+v", cs)
	}
}

func TestOwnedAcceptsLegacyRunner(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onJSON("GET /containers/old/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{Name: "/gha-ci-1"},
		Config: &container.Config{Labels: map[string]string{legacyKey(LabelManaged): "true", legacyKey(LabelOwner): "default/ci"}}})
	name, exists, err := d.Owned(context.Background(), "old", "default/ci")
	if err != nil || !exists || name != "gha-ci-1" {
		t.Fatalf("%q %v %v", name, exists, err)
	}
}

func TestImageLabelsReadLegacy(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onJSON("GET /images/img/json", map[string]any{"Id": "sha256:1", "Config": map[string]any{"Labels": map[string]string{
		"io.bbb.gha-scaleset.contract": "other/v9", "io.bbb.gha-scaleset.runtimes": "sysbox-runc,runc"}}})
	if err := d.CheckContract(context.Background(), "img", "github/v1"); err == nil {
		t.Fatal("legacy contract label not read")
	}
	if err := d.CheckRuntimeSupport(context.Background(), "img", "runc"); err != nil {
		t.Fatalf("legacy runtimes label not read: %v", err)
	}
}
