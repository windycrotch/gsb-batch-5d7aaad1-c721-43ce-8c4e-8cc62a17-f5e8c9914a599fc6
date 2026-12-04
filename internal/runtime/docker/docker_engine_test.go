package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/docker/docker/api/types/registry"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	dockerclient "github.com/docker/docker/client"
)

func TestNewDockerRejectsBadHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	if _, err := NewDocker(dockerclient.WithHost("no-scheme")); err == nil {
		t.Fatal("invalid host accepted")
	}
}

// --- Preflight ---------------------------------------------------------------

func preflightEngine(t *testing.T) (*fakeEngine, *Docker) {
	e, d := newFakeEngine(t)
	e.onJSON("GET /info", system.Info{Runtimes: map[string]system.RuntimeWithStatus{"runc": {}, "sysbox-runc": {}}})
	e.onJSON("GET /networks/gha", network.Inspect{Name: "gha"})
	e.onJSON("GET /images/runner:1/json", image.InspectResponse{ID: "sha256:1"})
	return e, d
}

func TestPreflightOK(t *testing.T) {
	e, d := preflightEngine(t)
	if err := d.Preflight(context.Background(), "sysbox-runc", runtime.PreflightSpec{Network: "gha", Image: "runner:1", Pull: false}); err != nil {
		t.Fatal(err)
	}
	if e.called("POST /images/create") {
		t.Fatal("pulled although pull=false")
	}
	for _, r := range []string{"GET /info", "GET /networks/gha", "GET /images/runner:1/json"} {
		if !e.called(r) {
			t.Errorf("missing request %s in %v", r, e.requests())
		}
	}
}

// A config naming a new runner image pulls it (no crash loop until someone
// pulls by hand, as on the 0.17.0 upgrade).
func TestPreflightPullsMissingImage(t *testing.T) {
	e, d := preflightEngine(t)
	pulled := false
	e.on("GET /images/runner:1/json", func(w http.ResponseWriter, r *http.Request) {
		if !pulled {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "No such image: runner:1"})
			return
		}
		writeJSON(w, http.StatusOK, image.InspectResponse{ID: "sha256:1"})
	})
	e.on("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		pulled = true
		writeJSON(w, http.StatusOK, map[string]string{"status": "Downloaded"})
	})
	if err := d.Preflight(context.Background(), "sysbox-runc", runtime.PreflightSpec{Network: "gha", Image: "runner:1", Pull: false}); err != nil {
		t.Fatal(err)
	}
	if !pulled {
		t.Fatal("missing image not pulled")
	}
}

func TestPreflightPullsWhenAsked(t *testing.T) {
	e, d := preflightEngine(t)
	var q string
	e.on("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.RawQuery
		writeJSON(w, http.StatusOK, map[string]string{"status": "Downloaded"})
	})
	if err := d.Preflight(context.Background(), "sysbox-runc", runtime.PreflightSpec{Network: "gha", Image: "runner:1", Pull: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q, "fromImage=docker.io%2Flibrary%2Frunner") || !strings.Contains(q, "tag=1") {
		t.Fatalf("pull query %q", q)
	}
	reqs := e.requests()
	if reqs[len(reqs)-1] != "GET /images/runner:1/json" {
		t.Fatalf("image must be inspected after the pull: %v", reqs)
	}
}

func TestPreflightErrors(t *testing.T) {
	cases := []struct {
		name string
		prep func(e *fakeEngine)
		rt   string
		pull bool
		want []string
	}{
		{"info fails", func(e *fakeEngine) { e.onErr("GET /info", 500) }, "sysbox-runc", false, []string{"docker info"}},
		{"runtime missing", func(*fakeEngine) {}, "kata", false, []string{`docker runtime "kata" not registered (have: runc, sysbox-runc)`}},
		{"sysbox missing", func(e *fakeEngine) {
			e.onJSON("GET /info", system.Info{Runtimes: map[string]system.RuntimeWithStatus{"runc": {}}})
		}, "sysbox-runc", false, []string{"(have: runc); install sysbox"}},
		{"network missing", func(e *fakeEngine) { e.onErr("GET /networks/gha", 404) }, "sysbox-runc", false, []string{`docker network "gha"`, "setup-network.sh"}},
		{"pull fails", func(e *fakeEngine) { e.onErr("POST /images/create", 500) }, "sysbox-runc", true, []string{"pull runner:1"}},
		{"image missing, pull fails", func(e *fakeEngine) {
			e.onErr("GET /images/runner:1/json", 404)
			e.onErr("POST /images/create", 500)
		}, "sysbox-runc", false, []string{"runner image runner:1 not present, and pulling it failed"}},
		{"inspect fails otherwise", func(e *fakeEngine) { e.onErr("GET /images/runner:1/json", 500) }, "sysbox-runc", false, []string{"runner image runner:1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, d := preflightEngine(t)
			c.prep(e)
			err := d.Preflight(context.Background(), c.rt, runtime.PreflightSpec{Network: "gha", Image: "runner:1", Pull: c.pull})
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

// --- CheckContract -----------------------------------------------------------

func TestCheckContract(t *testing.T) {
	cases := []struct {
		name    string
		labels  map[string]string
		noCfg   bool
		want    string
		wantErr string
	}{
		{"match", map[string]string{LabelContract: "github/v1"}, false, "github/v1", ""},
		{"unlabelled image accepted", nil, false, "github/v1", ""},
		{"no config accepted", nil, true, "github/v1", ""},
		{"mismatch", map[string]string{LabelContract: "gitlab/v1"}, false, "github/v1", `implements "gitlab/v1", but the driver needs "github/v1"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, d := newFakeEngine(t)
			// raw JSON: avoids importing the image-spec module just for the Config type
			resp := map[string]any{"Id": "x"}
			if !c.noCfg {
				resp["Config"] = map[string]any{"Labels": c.labels}
			}
			e.onJSON("GET /images/img/json", resp)
			err := d.CheckContract(context.Background(), "img", c.want)
			if c.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

func TestCheckContractEmptyWantSkipsInspect(t *testing.T) {
	e, d := newFakeEngine(t)
	if err := d.CheckContract(context.Background(), "img", ""); err != nil {
		t.Fatal(err)
	}
	if len(e.requests()) != 0 {
		t.Fatalf("requests made: %v", e.requests())
	}
}

func TestCheckContractInspectError(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onErr("GET /images/img/json", 500)
	if err := d.CheckContract(context.Background(), "img", "github/v1"); err == nil || !strings.Contains(err.Error(), "inspect img") {
		t.Fatalf("err = %v", err)
	}
}

// --- Start -------------------------------------------------------------------

func fullSpec() runtime.RunnerSpec {
	return runtime.RunnerSpec{
		SpecIdentity: runtime.SpecIdentity{Name: "gha-gloss-ci-abc", Owner: "gloss/ci", Profile: "gloss", ScaleSet: "ci"},
		Image:        "runner:1",
		Network:      "gha",
		ResourceLimits: runtime.ResourceLimits{CPUs: 1.5, MemoryMB: 2048, PidsLimit: 4096,
			Slice: "gha-runners-gloss.slice", CPUShares: 1536, MemoryLowMB: 512},
		IOLimits:   runtime.IOLimits{IODev: "8:0", IOReadBps: 100, IOWriteBps: 200, IOReadIOPS: 0, IOWriteIOPS: 40, IOWeight: 300},
		DiskDocker: "/srv/disk/docker", DiskWork: "/srv/disk/work",
		Mounts: []runtime.VolumeMount{
			{Source: "/stage/shared", Target: "/shared", ReadOnly: true, Env: "RUNNER_SHARED_DIR"},
			{Source: "/srv/tools", Target: "/tools"},
		},
		JobSlots: []runtime.JobSlot{
			{Kind: "repo", Slot: "/srv/repos/.slots/r", Mount: "/repo"},
			{Kind: "workflow", Slot: "/srv/wf/.slots/r", Mount: "/workflow"},
		},
		RegistryMirror: "http://10.0.0.1:5000",
		RegistryCache:  runtime.CacheSpec{URL: "http://10.0.0.1:5001", Token: "tok", Registries: []string{"ghcr.io", "docker.io"}},
		Env:            map[string]string{"B": "2", "A": "1"},
		Entrypoint:     []string{"/bin/sh"},
		DNS:            []string{"10.0.0.1", "192.0.2.10"},
	}
}

func TestStartSendsConfigAndStarts(t *testing.T) {
	e, d := newFakeEngine(t)
	var req container.CreateRequest
	var name string
	e.on("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		name = r.URL.Query().Get("name")
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		writeJSON(w, http.StatusCreated, container.CreateResponse{ID: "cid123"})
	})
	e.on("POST /containers/cid123/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	s := fullSpec()
	id, err := d.Start(context.Background(), Variant{OCIRuntime: "sysbox-runc"}, s)
	if err != nil || id != "cid123" {
		t.Fatalf("Start = %q, %v", id, err)
	}
	if name != s.Name {
		t.Fatalf("container name %q", name)
	}
	cfg, hc := req.Config, req.HostConfig
	if cfg == nil || hc == nil {
		t.Fatalf("incomplete create request: %+v", req)
	}
	if cfg.Image != "runner:1" || cfg.Hostname != s.Name || !reflect.DeepEqual([]string(cfg.Entrypoint), []string{"/bin/sh"}) {
		t.Errorf("config %+v", cfg)
	}
	wantLabels := map[string]string{}
	for k, v := range map[string]string{LabelManaged: "true", LabelOwner: "gloss/ci", LabelProfile: "gloss",
		LabelScaleSet: "ci", LabelRunner: s.Name, LabelCacheToken: "tok"} {
		wantLabels[k], wantLabels[legacyKey(k)] = v, v
	}
	if !reflect.DeepEqual(cfg.Labels, wantLabels) {
		t.Errorf("labels %v", cfg.Labels)
	}
	if !reflect.DeepEqual(cfg.Env, containerEnv(s)) {
		t.Errorf("env %v", cfg.Env)
	}
	if !reflect.DeepEqual(hc.DNS, []string{"10.0.0.1", "192.0.2.10"}) {
		t.Errorf("dns %v (rfc GHA-018: the runner's embedded DNS forwards to these)", hc.DNS)
	}
	if hc.Runtime != "sysbox-runc" || hc.NetworkMode != "gha" || hc.Privileged {
		t.Errorf("runtime/network/privileged: %q %q %v", hc.Runtime, hc.NetworkMode, hc.Privileged)
	}
	r := hc.Resources
	if r.NanoCPUs != 1_500_000_000 || r.Memory != 2048<<20 || r.MemorySwap != r.Memory || r.PidsLimit == nil || *r.PidsLimit != 4096 ||
		r.CgroupParent != "gha-runners-gloss.slice" || r.CPUShares != 1536 || r.MemoryReservation != 512<<20 {
		t.Errorf("resources %+v", r)
	}
	if len(r.BlkioDeviceReadBps) != 1 || r.BlkioDeviceReadBps[0].Path != "/dev/block/8:0" || r.BlkioDeviceReadBps[0].Rate != 100 ||
		r.BlkioDeviceWriteBps[0].Rate != 200 || r.BlkioDeviceReadIOps != nil || r.BlkioDeviceWriteIOps[0].Rate != 40 || r.BlkioWeight != 300 {
		t.Errorf("blkio %+v", r)
	}
	if hc.RestartPolicy.Name != container.RestartPolicyDisabled || hc.LogConfig.Type != "json-file" ||
		hc.LogConfig.Config["max-size"] != "20m" || hc.LogConfig.Config["max-file"] != "2" {
		t.Errorf("restart/log %+v %+v", hc.RestartPolicy, hc.LogConfig)
	}
	var got []string
	for _, m := range hc.Mounts {
		p := ""
		if m.BindOptions != nil {
			p = string(m.BindOptions.Propagation)
		}
		got = append(got, strings.Join([]string{string(m.Type), m.Source, m.Target, boolStr(m.ReadOnly), p}, "|"))
	}
	want := []string{
		"bind|/srv/disk/docker|/var/lib/docker|rw|",
		"bind|/srv/disk/work|/home/runner/_work|rw|",
		"bind|/stage/shared|/shared|ro|",
		"bind|/srv/tools|/tools|rw|",
		"bind|/srv/repos/.slots/r|/repo|rw|rslave",
		"bind|/srv/wf/.slots/r|/workflow|rw|rslave",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mounts\n got %v\nwant %v", got, want)
	}
	if !e.called("POST /containers/cid123/start") {
		t.Fatal("container not started")
	}
}

func boolStr(ro bool) string {
	if ro {
		return "ro"
	}
	return "rw"
}

func TestStartRemovesContainerWhenStartFails(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onJSON("POST /containers/create", container.CreateResponse{ID: "cid9"})
	e.onErr("POST /containers/cid9/start", 500)
	e.onJSON("GET /containers/cid9/json", container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{Name: "/r"},
		Config:            &container.Config{Labels: map[string]string{LabelManaged: "true", LabelOwner: "gloss/ci"}},
	})
	var delQuery string
	e.on("DELETE /containers/cid9", func(w http.ResponseWriter, r *http.Request) {
		delQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	})
	s := fullSpec()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	id, err := d.Start(ctx, Variant{OCIRuntime: "sysbox-runc"}, s)
	if err == nil || id != "" || !strings.Contains(err.Error(), "start "+s.Name) {
		t.Fatalf("Start = %q, %v", id, err)
	}
	if !e.called("DELETE /containers/cid9") {
		t.Fatalf("failed container not removed: %v", e.requests())
	}
	if !strings.Contains(delQuery, "force=1") || !strings.Contains(delQuery, "v=1") {
		t.Fatalf("remove query %q", delQuery)
	}
}

func TestStartCreateFails(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onErr("POST /containers/create", 409)
	if _, err := d.Start(context.Background(), Variant{OCIRuntime: "sysbox-runc"}, fullSpec()); err == nil || !strings.Contains(err.Error(), "create gha-gloss-ci-abc") {
		t.Fatalf("err = %v", err)
	}
	if e.called("POST /containers//start") || len(e.requests()) != 1 {
		t.Fatalf("requests after failed create: %v", e.requests())
	}
}

// --- config builders (pure) ----------------------------------------------------

func TestContainerEnvOrder(t *testing.T) {
	got := containerEnv(fullSpec())
	want := []string{
		"A=1", "B=2",
		"DOCKERD_REGISTRY_MIRROR=http://10.0.0.1:5000",
		"RUNBOX_REGISTRY_CACHE_URL=http://10.0.0.1:5001", "RUNBOX_REGISTRY_CACHE_TOKEN=tok", "RUNBOX_REGISTRY_CACHE_REGISTRIES=ghcr.io,docker.io",
		"GHA_REGISTRY_CACHE_URL=http://10.0.0.1:5001", "GHA_REGISTRY_CACHE_TOKEN=tok", "GHA_REGISTRY_CACHE_REGISTRIES=ghcr.io,docker.io",
		"GHA_GATEWAY_URL=http://10.0.0.1:5001", "GHA_GATEWAY_TOKEN=tok", "GHA_GATEWAY_REGISTRIES=ghcr.io,docker.io",
		"RUNNER_SHARED_DIR=/shared",
		"RUNNER_REPO_DIR=/repo", "RUNNER_WORKFLOW_DIR=/workflow", "RUNBOX_JOB_MOUNTS=/repo:/workflow", "GHA_SCALESET_JOB_MOUNTS=/repo:/workflow",
		"RUNBOX_DNS=10.0.0.1,192.0.2.10", "GHA_RUNNER_DNS=10.0.0.1,192.0.2.10",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("env\n got %v\nwant %v", got, want)
	}
	if env := containerEnv(runtime.RunnerSpec{}); len(env) != 0 {
		t.Fatalf("empty spec env %v", env)
	}
}

func TestRegistryCacheEnvNeedsAllParts(t *testing.T) {
	for _, g := range []runtime.CacheSpec{
		{Token: "t", Registries: []string{"r"}},
		{URL: "u", Registries: []string{"r"}},
		{URL: "u", Token: "t"},
	} {
		if env := registryCacheEnv(g); env != nil {
			t.Errorf("registryCacheEnv(%+v) = %v, want nil", g, env)
		}
	}
}

func TestContainerConfigWithoutTokenHasNoTokenLabel(t *testing.T) {
	s := fullSpec()
	s.RegistryCache.Token = ""
	if _, ok := containerConfig(s).Labels[LabelCacheToken]; ok {
		t.Fatal("token label set without token")
	}
}

func TestHostConfigMinimal(t *testing.T) {
	hc := hostConfig(Variant{OCIRuntime: "runc"}, runtime.RunnerSpec{Network: "n"})
	r := hc.Resources
	if r.BlkioDeviceReadBps != nil || r.BlkioDeviceWriteBps != nil || r.BlkioDeviceReadIOps != nil || r.BlkioDeviceWriteIOps != nil || r.BlkioWeight != 0 {
		t.Fatalf("blkio set without limits: %+v", r)
	}
	if hc.Mounts != nil || r.NanoCPUs != 0 || r.Memory != 0 || r.PidsLimit == nil || *r.PidsLimit != 0 {
		t.Fatalf("minimal host config %+v", hc)
	}
}

func TestApplyIOLimits(t *testing.T) {
	var r container.Resources
	// rates without a device are ignored; weight applies on its own
	applyIOLimits(&r, runtime.IOLimits{IOReadBps: 5, IOWeight: 10})
	if r.BlkioDeviceReadBps != nil || r.BlkioWeight != 10 {
		t.Fatalf("%+v", r)
	}
	r = container.Resources{}
	applyIOLimits(&r, runtime.IOLimits{IODev: "259:1", IOReadIOPS: 7})
	if r.BlkioWeight != 0 || r.BlkioDeviceReadBps != nil || len(r.BlkioDeviceReadIOps) != 1 ||
		r.BlkioDeviceReadIOps[0].Path != "/dev/block/259:1" || r.BlkioDeviceReadIOps[0].Rate != 7 {
		t.Fatalf("%+v", r)
	}
}

func TestThrottle(t *testing.T) {
	if throttle("8:0", 0) != nil {
		t.Fatal("rate 0 must mean unlimited (nil)")
	}
	got := throttle("8:16", 1<<20)
	if len(got) != 1 || got[0].Path != "/dev/block/8:16" || got[0].Rate != 1<<20 {
		t.Fatalf("%+v", got)
	}
}

func TestBindMountsOnlyJobSlots(t *testing.T) {
	ms := bindMounts(runtime.RunnerSpec{JobSlots: []runtime.JobSlot{{Kind: "repo", Slot: "/s", Mount: "/m"}}})
	if len(ms) != 1 || ms[0].Type != mount.TypeBind || ms[0].BindOptions.Propagation != mount.PropagationRSlave {
		t.Fatalf("%+v", ms)
	}
}

func TestSmallHelpers(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "abc", "0123456789ab": "0123456789ab", "0123456789abcdef": "0123456789ab"} {
		if got := short(in); got != want {
			t.Errorf("short(%q) = %q", in, got)
		}
	}
	if devPath("8:0") != "/dev/block/8:0" {
		t.Error("devPath")
	}
	cases := []struct {
		in   []string
		want string
	}{{nil, ""}, {[]string{"", ""}, ""}, {[]string{"", "b", "c"}, "b"}, {[]string{"a", "b"}, "a"}}
	for _, c := range cases {
		if got := firstNonEmpty(c.in...); got != c.want {
			t.Errorf("firstNonEmpty(%q) = %q", c.in, got)
		}
	}
	if runtime.OwnerKey("p", "s") != "p/s" {
		t.Error("OwnerKey")
	}
}

// --- Remove ------------------------------------------------------------------

func inspectWith(labels map[string]string) container.InspectResponse {
	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "cid", Name: "/prod-db"},
		Config:            &container.Config{Labels: labels},
	}
}

func TestRemove(t *testing.T) {
	own := map[string]string{LabelManaged: "true", LabelOwner: "gloss/ci"}
	cases := []struct {
		name     string
		inspect  func(e *fakeEngine)
		del      int // 0 = no handler registered
		wantErr  string
		wantDel  bool
		errIsNil bool
	}{
		{"missing is fine", func(e *fakeEngine) { e.onErr("GET /containers/cid/json", 404) }, 0, "", false, true},
		{"inspect error", func(e *fakeEngine) { e.onErr("GET /containers/cid/json", 500) }, 0, "boom", false, false},
		{"foreign owner refused", func(e *fakeEngine) {
			e.onJSON("GET /containers/cid/json", inspectWith(map[string]string{LabelManaged: "true", LabelOwner: "other/ci"}))
		}, 204, "refusing to remove cid (/prod-db): not a runner container of gloss/ci", false, false},
		{"unmanaged refused", func(e *fakeEngine) {
			e.onJSON("GET /containers/cid/json", inspectWith(map[string]string{LabelOwner: "gloss/ci"}))
		}, 204, "refusing", false, false},
		{"no config refused", func(e *fakeEngine) {
			e.onJSON("GET /containers/cid/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{Name: "/x"}})
		}, 204, "refusing", false, false},
		{"own removed", func(e *fakeEngine) { e.onJSON("GET /containers/cid/json", inspectWith(own)) }, 204, "", true, true},
		{"legacy default owner removed", func(e *fakeEngine) {
			e.onJSON("GET /containers/cid/json", inspectWith(map[string]string{LabelManaged: "true", LabelScaleSet: "ci"}))
		}, 204, "", true, true},
		{"gone during delete is fine", func(e *fakeEngine) { e.onJSON("GET /containers/cid/json", inspectWith(own)) }, 404, "", true, true},
		{"delete error", func(e *fakeEngine) { e.onJSON("GET /containers/cid/json", inspectWith(own)) }, 500, "boom", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, d := newFakeEngine(t)
			c.inspect(e)
			if c.del == 204 {
				e.on("DELETE /containers/cid", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
			} else if c.del != 0 {
				e.onErr("DELETE /containers/cid", c.del)
			}
			owner := "gloss/ci"
			if c.name == "legacy default owner removed" {
				owner = "default/ci"
			}
			err := d.Remove(context.Background(), "cid", owner)
			if c.errIsNil != (err == nil) || (c.wantErr != "" && !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
			if got := e.called("DELETE /containers/cid"); got != c.wantDel {
				t.Fatalf("delete called = %v, want %v (%v)", got, c.wantDel, e.requests())
			}
		})
	}
}

// --- List / CountManaged -----------------------------------------------------

func TestListFiltersByOwner(t *testing.T) {
	e, d := newFakeEngine(t)
	var q map[string][]string
	var all string
	e.on("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		all = r.URL.Query().Get("all")
		f, err := filters.FromJSON(r.URL.Query().Get("filters"))
		if err != nil {
			t.Error(err)
		}
		q = map[string][]string{"label": f.Get("label"), "status": f.Get("status")}
		writeJSON(w, http.StatusOK, []container.Summary{
			{ID: "a", Names: []string{"/gha-a"}, State: "running", Created: 100,
				Labels: map[string]string{LabelManaged: "true", LabelOwner: "default/ci", LabelRunner: "runner-a", LabelCacheToken: "new"}},
			{ID: "b", Names: []string{"/gha-b"}, State: "exited", Created: 200,
				Labels: map[string]string{LabelManaged: "true", LabelScaleSet: "ci", labelCacheTokenOld: "old"}},
			{ID: "c", Names: []string{"/gha-c"}, State: "running",
				Labels: map[string]string{LabelManaged: "true", LabelOwner: "gloss/ci"}},
			{ID: "d", State: "running", Labels: map[string]string{LabelManaged: "true", LabelOwner: "default/ci"}},
		})
	})
	cs, err := d.List(context.Background(), "default/ci")
	if err != nil {
		t.Fatal(err)
	}
	if all != "1" || !reflect.DeepEqual(q["label"], []string{legacyKey(LabelManaged) + "=true"}) || len(q["status"]) != 0 { // the last of the two queries
		t.Fatalf("query all=%q filters=%v", all, q)
	}
	want := []runtime.Container{
		{ID: "a", Name: "runner-a", Running: true, Created: time.Unix(100, 0), CacheToken: "new"},
		{ID: "b", Name: "gha-b", Running: false, Created: time.Unix(200, 0), CacheToken: "old"},
		{ID: "d", Name: "", Running: true, Created: time.Unix(0, 0)},
	}
	if !reflect.DeepEqual(cs, want) {
		t.Fatalf("got  %+v\nwant %+v", cs, want)
	}
}

func TestListError(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onErr("GET /containers/json", 500)
	if cs, err := d.List(context.Background(), "x/y"); err == nil || cs != nil {
		t.Fatalf("%v %v", cs, err)
	}
}

func TestCountManaged(t *testing.T) {
	e, d := newFakeEngine(t)
	var f filters.Args
	var all string
	e.on("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		all = r.URL.Query().Get("all")
		f, _ = filters.FromJSON(r.URL.Query().Get("filters"))
		writeJSON(w, http.StatusOK, []container.Summary{{ID: "1"}, {ID: "2"}, {ID: "3"}})
	})
	n, err := d.CountManaged(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	if all != "" || !reflect.DeepEqual(f.Get("label"), []string{legacyKey(LabelManaged) + "=true"}) || !reflect.DeepEqual(f.Get("status"), []string{"running"}) {
		t.Fatalf("all=%q filters=%v", all, f)
	}
	e.onErr("GET /containers/json", 500)
	if _, err := d.CountManaged(context.Background()); err == nil {
		t.Fatal("error swallowed")
	}
}

// --- Pid ---------------------------------------------------------------------

func TestPid(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onJSON("GET /containers/run/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		State: &container.State{Running: true, Pid: 4242}}})
	e.onJSON("GET /containers/0123456789abcdef/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		State: &container.State{Running: false, Pid: 0}}})
	e.onJSON("GET /containers/nostate/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{}})
	if pid, err := d.Pid(context.Background(), "run"); err != nil || pid != 4242 {
		t.Fatalf("%d %v", pid, err)
	}
	if _, err := d.Pid(context.Background(), "0123456789abcdef"); err == nil || err.Error() != "container 0123456789ab is not running" {
		t.Fatalf("err = %v", err)
	}
	if _, err := d.Pid(context.Background(), "nostate"); err == nil {
		t.Fatal("nil state accepted")
	}
	if _, err := d.Pid(context.Background(), "missing"); err == nil {
		t.Fatal("inspect error swallowed")
	}
}

// --- Wait --------------------------------------------------------------------

func TestWaitExited(t *testing.T) {
	e, d := newFakeEngine(t)
	var cond string
	e.on("POST /containers/c1/wait", func(w http.ResponseWriter, r *http.Request) {
		cond = r.URL.Query().Get("condition")
		writeJSON(w, http.StatusOK, container.WaitResponse{StatusCode: 1})
	})
	if err := d.Wait(context.Background(), "c1"); err != nil {
		t.Fatal(err)
	}
	if cond != string(container.WaitConditionNotRunning) {
		t.Fatalf("condition %q", cond)
	}
}

func TestWaitNotFoundIsDone(t *testing.T) {
	_, d := newFakeEngine(t)
	if err := d.Wait(context.Background(), "gone"); err != nil {
		t.Fatalf("missing container: %v", err)
	}
}

func TestWaitError(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onErr("POST /containers/c1/wait", 500)
	if err := d.Wait(context.Background(), "c1"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitContextCancel(t *testing.T) {
	e, d := newFakeEngine(t)
	e.on("POST /containers/c1/wait", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // never reports an exit
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := d.Wait(ctx, "c1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

// --- ReadFile ----------------------------------------------------------------

func serveArchive(t *testing.T, e *fakeEngine, id string, files map[string][]byte) *string {
	var path string
	e.on("GET /containers/"+id+"/archive", func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Query().Get("path")
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for n, b := range files {
			if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(b))}); err != nil {
				t.Error(err)
			}
			_, _ = tw.Write(b)
		}
		_ = tw.Close()
		st, _ := json.Marshal(container.PathStat{Name: "f", Size: 1})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(st))
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(buf.Bytes())
	})
	return &path
}

func TestReadFile(t *testing.T) {
	e, d := newFakeEngine(t)
	path := serveArchive(t, e, "c1", map[string][]byte{"status": []byte("ok\n")})
	b, err := d.ReadFile(context.Background(), "c1", "/run/status")
	if err != nil || string(b) != "ok\n" {
		t.Fatalf("%q %v", b, err)
	}
	if *path != "/run/status" {
		t.Fatalf("path %q", *path)
	}
}

func TestReadFileCapsAt1MiB(t *testing.T) {
	e, d := newFakeEngine(t)
	serveArchive(t, e, "c1", map[string][]byte{"big": bytes.Repeat([]byte("x"), 1<<20+100)})
	b, err := d.ReadFile(context.Background(), "c1", "/big")
	if err != nil || len(b) != 1<<20 {
		t.Fatalf("len %d %v", len(b), err)
	}
}

func TestReadFileErrors(t *testing.T) {
	e, d := newFakeEngine(t)
	serveArchive(t, e, "empty", nil)
	if _, err := d.ReadFile(context.Background(), "empty", "/x"); !errors.Is(err, io.EOF) {
		t.Fatalf("empty archive: %v", err)
	}
	if _, err := d.ReadFile(context.Background(), "missing", "/x"); err == nil {
		t.Fatal("missing container accepted")
	}
}

// sysbox-runc refuses the archive API on a container with a bind mount on a
// directory of its image; a running container's file is then read through
// /proc/<pid>/root (found live: the job claim of rfc GHA-038 was unreadable).
func TestReadFileFallsBackToProcRoot(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onErr("GET /containers/c1/archive", 500)
	e.onJSON("GET /containers/c1/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		State: &container.State{Running: true, Pid: 4242}}})
	var root, path string
	d.readRoot = func(r, p string) ([]byte, error) { root, path = r, p; return []byte("job_claim 1 o/r 2\n"), nil }
	b, err := d.ReadFile(context.Background(), "c1", "/run/gha-phases")
	if err != nil || string(b) != "job_claim 1 o/r 2\n" || root != "/proc/4242/root" || path != "/run/gha-phases" {
		t.Fatalf("%q %v root=%q path=%q", b, err, root, path)
	}
	e.onErr("GET /containers/c2/archive", 500)
	e.onJSON("GET /containers/c2/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		State: &container.State{Running: false}}})
	if _, err := d.ReadFile(context.Background(), "c2", "/x"); err == nil || strings.Contains(err.Error(), "not running") {
		t.Fatalf("stopped container: the archive error surfaces, got %v", err)
	}
}

// rfc GHA-018: the daemon registers the runner's IP on the runner network
// with the DNS forwarder.
func TestContainerIP(t *testing.T) {
	e, d := newFakeEngine(t)
	e.onJSON("GET /containers/cid1/json", container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{Name: "/r"},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"other": {IPAddress: "172.18.0.2"}, "gha": {IPAddress: "10.213.0.7"}}},
	})
	ip, err := d.ContainerIP(context.Background(), "cid1", "gha")
	if err != nil || ip.String() != "10.213.0.7" {
		t.Fatalf("ip %v %v", ip, err)
	}
	if _, err := d.ContainerIP(context.Background(), "cid1", "nope"); err == nil {
		t.Fatal("not on that network: error")
	}
	e.onErr("GET /containers/cid2/json", 404)
	if _, err := d.ContainerIP(context.Background(), "cid2", "gha"); err == nil {
		t.Fatal("inspect error must surface")
	}
}

// --- runner image credentials (rfc GHA-028) -----------------------------------

// pullAuth captures the X-Registry-Auth header of the pull ("" = none sent).
func pullAuth(t *testing.T, auth runtime.ImageAuth, pullErr bool) (header string, err error) {
	t.Helper()
	e, d := preflightEngine(t)
	pulled := false
	e.on("GET /images/runner:1/json", func(w http.ResponseWriter, r *http.Request) {
		if !pulled {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "No such image: runner:1"})
			return
		}
		writeJSON(w, http.StatusOK, image.InspectResponse{ID: "sha256:1"})
	})
	e.on("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Get("X-Registry-Auth")
		if pullErr {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "denied"})
			return
		}
		pulled = true
		writeJSON(w, http.StatusOK, map[string]string{"status": "Downloaded"})
	})
	err = d.EnsureImage(context.Background(), "runner:1", false, auth)
	return header, err
}

func TestEnsureImageAnonymous(t *testing.T) {
	h, err := pullAuth(t, runtime.ImageAuth{}, false)
	if err != nil || h != "" {
		t.Fatalf("anonymous pull sent auth %q (err %v)", h, err)
	}
}

func TestEnsureImageWithAuth(t *testing.T) {
	h, err := pullAuth(t, runtime.ImageAuth{Username: "bot", Password: "s3cr3t-token"}, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, derr := base64.URLEncoding.DecodeString(h)
	if derr != nil {
		t.Fatalf("auth header %q: %v", h, derr)
	}
	var got registry.AuthConfig
	if err := json.Unmarshal(raw, &got); err != nil || got.Username != "bot" || got.Password != "s3cr3t-token" {
		t.Fatalf("auth %+v (%v)", got, err)
	}
}

// A refused pull names the user, never the secret.
func TestEnsureImageAuthErrorHidesSecret(t *testing.T) {
	_, err := pullAuth(t, runtime.ImageAuth{Username: "bot", Password: "s3cr3t-token"}, true)
	if err == nil || !strings.Contains(err.Error(), "(as bot)") || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("error %v", err)
	}
}
