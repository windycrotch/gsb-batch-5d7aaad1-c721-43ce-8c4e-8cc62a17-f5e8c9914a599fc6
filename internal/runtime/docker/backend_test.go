package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

func TestSysboxRegistered(t *testing.T) {
	b, err := runtime.Get(SysboxName)
	if err != nil {
		t.Fatal(err)
	}
	c := b.Capabilities()
	if c.Isolation != runtime.IsolationContainerUserns || c.NestedNamespaces || !c.LiveVolumes || !c.Stats {
		t.Fatalf("sysbox caps %+v", c)
	}
	if b.(*Backend).OCIRuntime() != "sysbox-runc" {
		t.Fatal("oci runtime")
	}
}

// A backend whose client can't be opened fails every call with that error
// (no panic, no partial work).
func TestBackendClientError(t *testing.T) {
	b := NewBackend("x", Variant{OCIRuntime: "x"}, runtime.Capabilities{})
	b.dialOpts = func() (*Docker, error) { return nil, errors.New("no socket") }
	ctx := context.Background()
	c := runtime.Handle{Backend: "x", ID: "c"}
	errs := []error{b.Preflight(ctx, runtime.PreflightSpec{}), b.Wait(ctx, c), b.Remove(ctx, c, "o")}
	_, e := b.Start(ctx, runtime.RunnerSpec{})
	errs = append(errs, e)
	_, e = b.List(ctx, "o")
	errs = append(errs, e)
	_, e = b.CountManaged(ctx)
	errs = append(errs, e)
	_, e = b.ReadFile(ctx, c, "/f")
	errs = append(errs, e)
	_, e = b.Addr(ctx, c, "n")
	errs = append(errs, e)
	_, e = b.Attacher(ctx, c)
	errs = append(errs, e)
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "docker client: no socket") {
			t.Errorf("call %d: %v", i, err)
		}
	}
}

// The backend delegates to the Docker adapter and sets its OCI runtime.
func TestBackendDelegates(t *testing.T) {
	e, d := newFakeEngine(t)
	b := NewBackend("rt-x", Variant{OCIRuntime: "oci-x"}, runtime.Capabilities{})
	b.UseClient(d)
	if got, _ := b.Client(); got != d {
		t.Fatal("UseClient not used")
	}
	var req container.CreateRequest
	e.on("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusCreated, container.CreateResponse{ID: "cid1"})
	})
	e.on("POST /containers/cid1/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	ctx := context.Background()
	s := fullSpec()
	if h, err := b.Start(ctx, s); err != nil || h != (runtime.Handle{Backend: "rt-x", ID: "cid1"}) || req.HostConfig == nil || req.HostConfig.Runtime != "oci-x" {
		t.Fatalf("start %v %v runtime %+v", h, err, req.HostConfig)
	}
	cid1 := runtime.Handle{Backend: "rt-x", ID: "cid1"}
	e.onJSON("GET /containers/cid1/json", container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{Name: "/r", State: &container.State{Running: true, Pid: 99}},
		NetworkSettings:   &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"gha": {IPAddress: "10.213.0.5"}}},
	})
	if p, err := b.Pid(ctx, cid1); err != nil || p != 99 {
		t.Fatalf("pid %d %v", p, err)
	}
	if a, err := b.Addr(ctx, cid1, "gha"); err != nil || a.String() != "10.213.0.5" {
		t.Fatalf("addr %v %v", a, err)
	}
	if f, err := b.Attacher(ctx, cid1); err != nil || f == nil {
		t.Fatalf("attacher %v", err)
	}
	e.onJSON("GET /containers/json", []container.Summary{})
	if n, err := b.CountManaged(ctx); err != nil || n != 0 {
		t.Fatalf("count %d %v", n, err)
	}
	e.onJSON("GET /containers/json", []container.Summary{{ID: "cid1", Names: []string{"/r"}, State: "running", Labels: map[string]string{LabelOwner: "o/ci", LabelManaged: "true", LabelRuntime: "rt-x"}}})
	if l, err := b.List(ctx, "o/ci"); err != nil || len(l) != 1 || l[0].Handle != cid1 {
		t.Fatalf("list %v %v", l, err)
	}
	if err := b.Preflight(ctx, runtime.PreflightSpec{Network: "gha", Image: "img"}); err == nil {
		t.Fatal("preflight against an engine without /info must fail")
	}
	if !e.called("GET /info") {
		t.Fatalf("preflight did not reach the engine: %v", e.requests())
	}
	_ = b.Wait(ctx, cid1)
	_, _ = b.ReadFile(ctx, cid1, "/run/x")
	if !e.called("POST /containers/cid1/wait") || !e.called("GET /containers/cid1/archive") {
		t.Fatalf("wait/readfile not delegated: %v", e.requests())
	}
}

// runc (rfc GHA-017): privileged, own anonymous volume for the nested
// /var/lib/docker unless the disk cap binds one; no per-job volumes.
func TestRuncVariant(t *testing.T) {
	b, err := runtime.Get(RuncName)
	if err != nil {
		t.Fatal(err)
	}
	c := b.Capabilities()
	if c.Isolation != runtime.IsolationContainer || c.LiveVolumes || !c.NestedNamespaces || b.(*Backend).OCIRuntime() != "runc" {
		t.Fatalf("runc caps %+v", c)
	}
	v := b.(*Backend).v
	hc := hostConfig(v, runtime.RunnerSpec{Network: "n"})
	if hc.Privileged || len(hc.Mounts) != 1 || hc.Mounts[0].Type != "volume" || hc.Mounts[0].Target != "/var/lib/docker" {
		t.Fatalf("runc host config: privileged=%v mounts=%+v", hc.Privileged, hc.Mounts)
	}
	// confined: no host devices (default device cgroup), no module/rawio/boot
	if strings.Join(hc.CapAdd, ",") != "ALL" || strings.Join(hc.CapDrop, ",") != "SYS_MODULE,SYS_RAWIO,SYS_BOOT" ||
		strings.Join(hc.SecurityOpt, ",") != "seccomp=unconfined,apparmor=unconfined" || len(hc.Devices) != 0 ||
		hc.MaskedPaths == nil || len(hc.MaskedPaths) != 0 || hc.ReadonlyPaths == nil || len(hc.ReadonlyPaths) != 0 {
		t.Fatalf("runc confinement: %+v %+v %+v %+v %v %v", hc.CapAdd, hc.CapDrop, hc.SecurityOpt, hc.Devices, hc.MaskedPaths, hc.ReadonlyPaths)
	}
	capped := hostConfig(v, runtime.RunnerSpec{Network: "n", DiskDocker: "/d/docker"})
	if len(capped.Mounts) != 1 || capped.Mounts[0].Type != "bind" || capped.Mounts[0].Source != "/d/docker" {
		t.Fatalf("capped runc must bind the disk image only: %+v", capped.Mounts)
	}
	// a configured volume at /var/lib/docker (e.g. a cloned one) replaces
	// the anonymous volume too: nothing about Docker, just "already mounted"
	vol := hostConfig(v, runtime.RunnerSpec{Network: "n", Mounts: []runtime.VolumeMount{{Source: "/stage/clone-d-r1", Target: "/var/lib/docker/"}}})
	if len(vol.Mounts) != 1 || vol.Mounts[0].Type != "bind" || vol.Mounts[0].Source != "/stage/clone-d-r1" {
		t.Fatalf("a volume at /var/lib/docker: %+v", vol.Mounts)
	}
	if sb := hostConfig(Variant{OCIRuntime: "sysbox-runc"}, runtime.RunnerSpec{Network: "n"}); sb.Privileged || len(sb.Mounts) != 0 || sb.CapAdd != nil || sb.SecurityOpt != nil {
		t.Fatalf("sysbox host config changed: %+v", sb)
	}
}

// The confined env var reaches the runner; the image must declare runc.
func TestRuncStartAndImageSupport(t *testing.T) {
	e, d := newFakeEngine(t)
	var req container.CreateRequest
	e.on("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusCreated, container.CreateResponse{ID: "c"})
	})
	e.on("POST /containers/c/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if _, err := d.Start(context.Background(), Variant{OCIRuntime: "runc", Confined: true}, fullSpec()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(req.Config.Env, EnvConfined+"=1") {
		t.Fatalf("confined env missing: %v", req.Config.Env)
	}
	for _, c := range []struct {
		labels map[string]string
		rt     string
		ok     bool
	}{
		{nil, "sysbox-runc", true}, {nil, "runc", false},
		{map[string]string{LabelRuntimes: "sysbox-runc, runc"}, "runc", true},
		{map[string]string{LabelRuntimes: "sysbox-runc"}, "runc", false},
	} {
		e.onJSON("GET /images/img/json", map[string]any{"Id": "x", "Config": map[string]any{"Labels": c.labels}})
		err := d.CheckRuntimeSupport(context.Background(), "img", c.rt)
		if (err == nil) != c.ok {
			t.Errorf("labels %v runtime %s: %v", c.labels, c.rt, err)
		}
	}
	e.onErr("GET /images/img/json", 500)
	if err := d.CheckRuntimeSupport(context.Background(), "img", "runc"); err == nil {
		t.Fatal("inspect error not returned")
	}
}

// Containers started before the runtime label: adopted as sysbox-runc.
func TestListLegacyRuntime(t *testing.T) {
	e, d := newFakeEngine(t)
	b := NewBackend(RuncName, Variant{OCIRuntime: "runc"}, runtime.Capabilities{})
	b.UseClient(d)
	e.onJSON("GET /containers/json", []container.Summary{
		{ID: "old", Names: []string{"/a"}, Labels: map[string]string{LabelOwner: "o/ci", LabelManaged: "true"}},
		{ID: "new", Names: []string{"/b"}, Labels: map[string]string{LabelOwner: "o/ci", LabelManaged: "true", LabelRuntime: RuncName}},
	})
	cs, err := b.List(context.Background(), "o/ci")
	if err != nil || len(cs) != 2 || cs[0].Backend != SysboxName || cs[1].Backend != RuncName {
		t.Fatalf("list %+v %v", cs, err)
	}
}

// rfc GHA-026 runner.sandbox: unset leaves the host config as before;
// set maps to tmpfs /tmp, shm size, read-only paths (Docker's defaults kept).
func TestSandboxHostConfig(t *testing.T) {
	v := Variant{OCIRuntime: "sysbox-runc"}
	plain := hostConfig(v, runtime.RunnerSpec{Network: "n"})
	if plain.Tmpfs != nil || plain.ShmSize != 0 || plain.ReadonlyPaths != nil {
		t.Fatalf("unset sandbox changed the host config: %+v %d %v", plain.Tmpfs, plain.ShmSize, plain.ReadonlyPaths)
	}
	s := runtime.RunnerSpec{Network: "n", RunnerState: runtime.RunnerState{Sandbox: runtime.SandboxSpec{TmpMB: 512, TmpNoexec: true, ShmMB: 256, ReadOnly: []string{"/etc/ssl"}}}}
	hc := hostConfig(v, s)
	if hc.Tmpfs["/tmp"] != "rw,nosuid,nodev,size=512m,mode=1777,noexec" || hc.ShmSize != 256<<20 {
		t.Fatalf("tmpfs %v shm %d", hc.Tmpfs, hc.ShmSize)
	}
	if strings.Join(hc.ReadonlyPaths, ",") != "/proc/bus,/proc/fs,/proc/irq,/proc/sys,/proc/sysrq-trigger,/etc/ssl" {
		t.Fatalf("readonly %v", hc.ReadonlyPaths)
	}
	// confined runc: masks lifted (empty), the configured read-only paths added
	rc := hostConfig(Variant{OCIRuntime: "runc", Confined: true}, s)
	if strings.Join(rc.ReadonlyPaths, ",") != "/etc/ssl" || len(rc.MaskedPaths) != 0 {
		t.Fatalf("confined readonly %v masked %v", rc.ReadonlyPaths, rc.MaskedPaths)
	}
}

// rfc GHA-026 runner.sticky in the Docker adapter: the first runner starts
// from the runner image with named volumes and the sticky labels; removal
// commits it; the next starts from the commit if it was built on the same
// image, else the state is dropped first.
func TestStickyDocker(t *testing.T) {
	e, d := newFakeEngine(t)
	var creates []container.CreateRequest
	e.on("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var req container.CreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		creates = append(creates, req)
		writeJSON(w, http.StatusCreated, container.CreateResponse{ID: "c1"})
	})
	e.on("POST /containers/c1/start", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	e.onJSON("GET /images/runner:1/json", map[string]any{"Id": "sha256:base1"})
	e.onErr("GET /images/runbox-sticky/p_ci:latest/json", 404)
	s := fullSpec()
	s.Image, s.Sticky, s.DiskDocker, s.DiskWork = "runner:1", "p/ci", "", ""
	ctx := context.Background()
	if _, err := d.Start(ctx, Variant{Backend: "sysbox-runc", OCIRuntime: "sysbox-runc"}, s); err != nil {
		t.Fatal(err)
	}
	c := creates[0]
	if c.Config.Image != "runner:1" || c.Config.Labels[LabelSticky] != "p/ci" || c.Config.Labels[LabelStickyBase] != "sha256:base1" {
		t.Fatalf("first start: image %s labels %v", c.Config.Image, c.Config.Labels)
	}
	if c.HostConfig.Mounts[0].Source != "runbox-sticky-p_ci-docker" || c.HostConfig.Mounts[1].Target == "/home/runner/_work" {
		t.Fatalf("mounts %+v", c.HostConfig.Mounts[:2])
	}
	// removal commits first
	e.onJSON("GET /containers/c1/json", container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{Name: "/r"},
		Config: &container.Config{Labels: map[string]string{LabelManaged: "true", LabelOwner: s.Owner, LabelSticky: "p/ci", LabelStickyBase: "sha256:base1"}}})
	var commitQ string
	e.on("POST /commit", func(w http.ResponseWriter, r *http.Request) {
		commitQ = r.URL.RawQuery
		writeJSON(w, http.StatusCreated, map[string]string{"Id": "sha256:kept"})
	})
	e.on("DELETE /containers/c1", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if err := d.Remove(ctx, "c1", s.Owner); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(commitQ, "runbox-sticky%2Fp_ci") || !strings.Contains(commitQ, "tag=latest") {
		t.Fatalf("commit query %q", commitQ)
	}
	// next start: from the kept image (same base)
	e.onJSON("GET /images/runbox-sticky/p_ci:latest/json", map[string]any{"Id": "sha256:kept", "Config": map[string]any{"Labels": map[string]string{LabelStickyBase: "sha256:base1"}}})
	if _, err := d.Start(ctx, Variant{OCIRuntime: "sysbox-runc"}, s); err != nil {
		t.Fatal(err)
	}
	if creates[1].Config.Image != "runbox-sticky/p_ci:latest" {
		t.Fatalf("second start from %s", creates[1].Config.Image)
	}
	// runner image changed: state dropped, start from the runner image
	e.onJSON("GET /images/runbox-sticky/p_ci:latest/json", map[string]any{"Id": "sha256:kept", "Config": map[string]any{"Labels": map[string]string{LabelStickyBase: "sha256:old"}}})
	e.onJSON("DELETE /images/runbox-sticky/p_ci:latest", []map[string]string{})
	e.on("DELETE /volumes/runbox-sticky-p_ci-docker", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	e.on("DELETE /volumes/runbox-sticky-p_ci-work", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if _, err := d.Start(ctx, Variant{OCIRuntime: "sysbox-runc"}, s); err != nil {
		t.Fatal(err)
	}
	if creates[2].Config.Image != "runner:1" || !e.called("DELETE /volumes/runbox-sticky-p_ci-docker") {
		t.Fatalf("image change: started from %s; reset requests %v", creates[2].Config.Image, e.requests())
	}
	// reset via the backend; a missing state is fine
	e.onErr("DELETE /images/runbox-sticky/p_ci:latest", 404)
	e.onErr("DELETE /volumes/runbox-sticky-p_ci-docker", 404)
	e.onErr("DELETE /volumes/runbox-sticky-p_ci-work", 404)
	b := NewBackend("x", Variant{OCIRuntime: "sysbox-runc"}, runtime.Capabilities{})
	b.UseClient(d)
	if err := b.StickyReset(ctx, "p/ci"); err != nil {
		t.Fatal(err)
	}
	if StickyName("P/CI:x") != "p_ci_x" {
		t.Fatal("name")
	}
	s.Sticky = "bad key!"
	if _, err := d.Start(ctx, Variant{OCIRuntime: "sysbox-runc"}, s); err == nil {
		t.Fatal("bad key accepted")
	}
}
