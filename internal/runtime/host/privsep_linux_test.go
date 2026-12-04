//go:build linux

package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/privhelper"
	"github.com/bigbadbyte/runbox/internal/runtime/host/sandbox"
)

// The backend over the helper: Client -> socket pair -> Serve -> Local
// (with the fake Sys): a host runner starts and is removed exactly like
// with Local in-process; requests outside the policy are refused.
func TestBackendThroughHelper(t *testing.T) {
	b, e, sys := setup(t)
	p, c, err := privhelper.Pair()
	if err != nil {
		t.Fatal(err)
	}
	pol := privhelper.Policy{Dir: Dir, Slices: map[string]bool{"": true, "runbox-runners-p.slice": true}}
	local := &Local{Sys: sys, Self: "/usr/local/bin/gha-scaleset", Allowed: func(p string) bool {
		return p == "/srv/s" || strings.HasPrefix(p, "/srv/r/.slots/")
	}}
	done := make(chan error, 1)
	go func() { done <- Serve(privhelper.NewConn(p), pol, local) }()
	cl := Client{C: privhelper.NewConn(c)}
	b.UseRoot(cl)
	ctx := context.Background()
	h, err := b.Start(ctx, spec("r1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, m := sys.counts(); !sys.UnitActive("runbox-host-runner-"+h.ID[:12]) || m != 1 || e.exports != 1 {
		t.Fatalf("not started via helper: mounts %d", m)
	}
	_ = os.WriteFile(filepath.Join(runnerDir("r1"), "merged", "phases"), []byte("x 1"), 0o644)
	if got, err := b.ReadFile(ctx, h, "/phases"); err != nil || string(got) != "x 1" {
		t.Fatalf("readfile via helper: %q %v", got, err)
	}
	if err := b.Remove(ctx, h, "p/ci"); err != nil {
		t.Fatalf("remove via helper: %v", err)
	}
	if u, m := sys.counts(); u != 0 || m != 0 {
		t.Fatalf("left after remove: units %d mounts %d", u, m)
	}
	// refused: a bind outside the configured volumes, a foreign slice, a non-runner unit
	sp := sandbox.Spec{Root: layout{runnerDir("evil")}.merged(), Argv: []string{"/x"},
		Binds: []sandbox.Bind{{Source: "/etc", Target: "/mnt/etc"}}}
	if err := cl.PrepareRoot(Prepare{Runner: "evil", ImageID: testImageID, Spec: sp}); err == nil || !strings.Contains(err.Error(), "not a configured volume") {
		t.Fatalf("bind /etc: %v", err)
	}
	sp.Binds, sp.Root = nil, "/"
	if err := cl.PrepareRoot(Prepare{Runner: "evil", ImageID: testImageID, Spec: sp}); err == nil || !strings.Contains(err.Error(), "not the runner's") {
		t.Fatalf("root /: %v", err)
	}
	if err := cl.StartUnit(UnitRequest{Runner: "r", Unit: "runbox-host-runner-0123456789ab", Slice: "system.slice", NetPid: 9}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("foreign slice: %v", err)
	}
	if err := cl.StopUnit("sshd"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("stop sshd: %v", err)
	}
	if _, err := cl.ReadFile("r", "/a/../../etc/shadow"); err == nil {
		t.Fatal("read outside the runner accepted")
	}
	cl.C.Close()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestHandleRejectsGarbage(t *testing.T) {
	pol := privhelper.Policy{Dir: t.TempDir(), Slices: map[string]bool{"": true}}
	if r := handle([]byte("{"), -1, pol, &Local{}); !strings.Contains(r.Err, "refused") {
		t.Fatal(r)
	}
	b, _ := json.Marshal(privhelper.Request{Op: privhelper.OpUnpackImage, ImageID: testImageID})
	if r := handle(b, -1, pol, &Local{}); !strings.Contains(r.Err, "no image stream") {
		t.Fatal(r)
	}
	b, _ = json.Marshal(privhelper.Request{Op: privhelper.OpPrepareRoot, Runner: "r", ImageID: testImageID, Spec: []byte("{bad")})
	if r := handle(b, -1, pol, &Local{}); r.Err == "" {
		t.Fatal("bad spec accepted")
	}
}
