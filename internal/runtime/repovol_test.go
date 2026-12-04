package runtime_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/testutil"
)

func TestRepoDirRejectsEscapes(t *testing.T) {
	base := "/srv/gha/repos"
	ok := map[[2]string]string{
		{"bigbadbyte", "lib-devops"}:   "/srv/gha/repos/bigbadbyte/lib-devops",
		{"BigBadByte", "Lib.Devops_2"}: "/srv/gha/repos/bigbadbyte/lib.devops_2",
	}
	for in, want := range ok {
		got, err := runtime.RepoDir(base, in[0], in[1])
		if err != nil || got != want {
			t.Errorf("runtime.RepoDir(%v) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range [][2]string{{"..", "x"}, {"o", ".."}, {"o", "."}, {"o", ".hidden"}, {"o/x", "r"}, {"o", "r/../../etc"},
		{"", "r"}, {"o", ""}, {"o", "a b"}, {".slots", "x"}} {
		if p, err := runtime.RepoDir(base, bad[0], bad[1]); err == nil {
			t.Errorf("runtime.RepoDir(%q) = %q, want error", bad, p)
		}
	}
}

func TestSlotLifecycle(t *testing.T) {
	base := t.TempDir()
	m := &testutil.FakeMounter{}
	v := &runtime.JobVolume{Kind: "repo", Base: base, Mount: "/mnt/repo", M: m}

	slot, err := v.PrepareSlot("gha-default-abcd")
	if err != nil {
		t.Fatal(err)
	}
	if slot != filepath.Join(base, ".slots", "gha-default-abcd") {
		t.Fatalf("slot %s", slot)
	}
	if st, err := os.Stat(slot); err != nil || !st.IsDir() {
		t.Fatal("slot dir not created")
	}
	if len(m.Shared) != 1 || m.Shared[0] != filepath.Join(base, ".slots") {
		t.Fatalf("slots root not made shared: %v", m.Shared)
	}

	dir, err := v.Attach("gha-default-abcd", []string{"BigBadByte", "lib-devops"}, 4242)
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(base, "bigbadbyte", "lib-devops") {
		t.Fatalf("repo dir %s", dir)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatal("repo dir not created on demand")
	}
	if m.AttachedSrc(slot) != dir || m.Pids[slot] != 4242 {
		t.Fatalf("attach: %v %v", m.Attached, m.Pids)
	}

	names, _ := v.Slots()
	if len(names) != 1 || names[0] != "gha-default-abcd" {
		t.Fatalf("slots %v", names)
	}
	if err := v.Release("gha-default-abcd"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(slot); !os.IsNotExist(err) {
		t.Fatal("slot not removed")
	}
	if m.AttachedSrc(slot) != "" {
		t.Fatal("not detached")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("repo data must survive runner release")
	}
	if err := v.Release("gha-default-abcd"); err != nil {
		t.Fatalf("release must be idempotent: %v", err)
	}
}

func TestAttachRefusesBadRepoNames(t *testing.T) {
	v := &runtime.JobVolume{Kind: "repo", Base: t.TempDir(), M: &testutil.FakeMounter{}}
	if _, err := v.PrepareSlot("r1"); err != nil {
		t.Fatal(err)
	}
	for _, key := range [][]string{{"..", "etc"}, {"o", ".slots"}, {}, {"o", "r", "../../x"}} {
		if _, err := v.Attach("r1", key, 1); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
}

func TestWorkflowKey(t *testing.T) {
	ok := []struct {
		owner, repo, ref string
		want             string
	}{
		{"bigbadbyte", "lib-devops", "bigbadbyte/lib-devops/.github/workflows/ci.yml@refs/heads/main", "bigbadbyte/lib-devops/ci"},
		{"bigbadbyte", "lib-devops", "bigbadbyte/lib-devops/.github/workflows/chart-base-release.yaml@refs/tags/v1", "bigbadbyte/lib-devops/chart-base-release"},
		{"bigbadbyte", "lib-devops", "bigbadbyte/lib-devops/.github/workflows/pr.yml@refs/pull/12/merge", "bigbadbyte/lib-devops/pr"},
		{"bigbadbyte", "lib-devops", "bigbadbyte/lib-devops/.github/workflows/ci.yml", "bigbadbyte/lib-devops/ci"}, // no @ref
		// reusable workflow from another repo: keyed by the CALLING repo, never shared across repos
		{"acme", "app", "bigbadbyte/.github/.github/workflows/docker_buildx.yaml@main", "acme/app/docker_buildx"},
		{"other", "svc", "bigbadbyte/.github/.github/workflows/docker_buildx.yaml@main", "other/svc/docker_buildx"},
	}
	for _, c := range ok {
		k, err := runtime.WorkflowKey(c.owner, c.repo, c.ref)
		if err != nil || strings.Join(k, "/") != c.want {
			t.Errorf("runtime.WorkflowKey(%q) = %v, %v; want %s", c.ref, k, err, c.want)
		}
		if _, err := runtime.KeyDir("/b", k...); err != nil {
			t.Errorf("valid key %v rejected by runtime.KeyDir: %v", k, err)
		}
	}
	for _, bad := range []string{"", "nope", "o/r/.github/workflows/", "o/r/.github/workflows/sub/x.yml@main", "o/r/.github/workflows/.yml"} {
		if k, err := runtime.WorkflowKey("o", "r", bad); err == nil {
			t.Errorf("runtime.WorkflowKey(%q) = %v, want error", bad, k)
		}
	}
	// a workflow file name that would escape is caught by runtime.KeyDir
	k, err := runtime.WorkflowKey("o", "r", "o/r/.github/workflows/..yml@x")
	if err == nil {
		if _, err := runtime.KeyDir("/b", k...); err == nil {
			t.Errorf("escaping key %v accepted", k)
		}
	}
}

func TestDifferentKindsDoNotCollide(t *testing.T) {
	base := t.TempDir()
	m := &testutil.FakeMounter{}
	repo := &runtime.JobVolume{Kind: "repo", Base: base + "/repos", M: m}
	wf := &runtime.JobVolume{Kind: "workflow", Base: base + "/workflows", M: m}
	for _, v := range []*runtime.JobVolume{repo, wf} {
		if _, err := v.PrepareSlot("r1"); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := repo.Attach("r1", []string{"o", "r"}, 1)
	k, _ := runtime.WorkflowKey("o", "r", "o/r/.github/workflows/ci.yml@main")
	b, _ := wf.Attach("r1", k, 1)
	if a == b || m.AttachedSrc(runtime.SlotDir(base+"/repos", "r1")) != a || m.AttachedSrc(runtime.SlotDir(base+"/workflows", "r1")) != b {
		t.Fatalf("attachments mixed up: repo=%s wf=%s %v", a, b, m.Attached)
	}
}

func TestAttachPassesModeFlags(t *testing.T) {
	m := &testutil.FakeMounter{}
	v := &runtime.JobVolume{Kind: "repo", Base: t.TempDir(), ReadOnly: true, NoExec: true, M: m}
	if _, err := v.PrepareSlot("r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Attach("r1", []string{"o", "r"}, 1); err != nil {
		t.Fatal(err)
	}
	if got := m.Opts[runtime.SlotDir(v.Base, "r1")]; got != [2]bool{true, true} {
		t.Fatalf("ro/noexec not passed to mounter: %v", got)
	}
}
