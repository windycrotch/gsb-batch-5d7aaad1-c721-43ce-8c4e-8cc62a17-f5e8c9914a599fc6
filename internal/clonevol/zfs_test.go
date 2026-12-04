package clonevol

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func zfsWith(r *recExec) *ZFS {
	if r.out == nil {
		r.out = map[string]string{}
	}
	r.out["zfs list -H -o name,mountpoint"] = "tank\t/tank\ntank/gha\t/srv/gha/docker\n"
	z := &ZFS{X: r.run}
	return z
}

func TestZFSCheckAndMapping(t *testing.T) {
	r := &recExec{}
	z := zfsWith(r)
	if err := z.Check("/srv/gha/docker"); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"/srv/gha/docker/active":     "tank/gha/active",
		"/srv/gha/docker/clones/r1":  "tank/gha/clones-r1",
		"/srv/gha/docker/stage/r1":   "tank/gha/stage-r1",
		"/srv/gha/docker/latest.new": "tank/gha/latest.new",
	} {
		if got, err := z.dataset(in); err != nil || got != want {
			t.Errorf("%s -> %s %v, want %s", in, got, err, want)
		}
	}
	if _, err := z.dataset("/elsewhere/x"); err == nil {
		t.Fatal("outside the pool")
	}
	if err := (&ZFS{X: r.run}).Check("/srv/other"); err == nil || !strings.Contains(err.Error(), "zfs create -o mountpoint=/srv/other") {
		t.Fatalf("not a dataset mountpoint: %v", err)
	}
	if _, err := (&ZFS{X: r.run}).dataset("/srv/gha/docker/active"); err == nil {
		t.Fatal("dataset before Check")
	}
}

func TestZFSCommands(t *testing.T) {
	r := &recExec{out: map[string]string{
		"zfs get -H -o value origin tank/gha/clones-r1": "tank/gha/active@clone-r1\n",
		"zfs get -H -p -o value referenced":             "4317704192\n",
		"zfs get -H -p -o value written":                "172032\n",
		"zfs get -H -p -o value available":              "80000000000\n",
	}}
	z := zfsWith(r)
	_ = z.Check("/srv/gha/docker")
	r.calls = nil
	_ = z.Snapshot("/srv/gha/docker/active", "/srv/gha/docker/clones/r1", false)
	_ = z.Snapshot("/srv/gha/docker/stage/r1", "/srv/gha/docker/latest.new", true)
	_ = z.Snapshot("", "/srv/gha/docker/empty", false)
	_ = z.Limit("/srv/gha/docker/clones/r1", 80<<30)
	_ = z.Limit("/srv/gha/docker/clones/r1", 0)
	_ = z.Rename("/srv/gha/docker/latest", "/srv/gha/docker/active")
	_ = z.Delete("/srv/gha/docker/clones/r1")
	want := []string{
		"zfs destroy tank/gha/active@clone-r1",
		"zfs snapshot tank/gha/active@clone-r1",
		"zfs clone -o mountpoint=/srv/gha/docker/clones/r1 -o readonly=off tank/gha/active@clone-r1 tank/gha/clones-r1",
		"zfs mount tank/gha/clones-r1",
		"zfs destroy tank/gha/stage-r1@clone-latest.new",
		"zfs snapshot tank/gha/stage-r1@clone-latest.new",
		"zfs clone -o mountpoint=/srv/gha/docker/latest.new -o readonly=on tank/gha/stage-r1@clone-latest.new tank/gha/latest.new",
		"zfs mount tank/gha/latest.new",
		"zfs create -o mountpoint=/srv/gha/docker/empty -o readonly=off tank/gha/empty",
		"zfs mount tank/gha/empty",
		"zfs set refquota=85899345920 tank/gha/clones-r1",
		"zfs set refquota=none tank/gha/clones-r1",
		"zfs rename tank/gha/latest tank/gha/active",
		"zfs set mountpoint=/srv/gha/docker/active tank/gha/active",
		"zfs get -H -o value origin tank/gha/clones-r1",
		"zfs destroy -r tank/gha/clones-r1",
		"zfs destroy tank/gha/active@clone-r1",
		"zfs list -H -o name -d 1 -t filesystem tank/gha",
	}
	if got := strings.Join(r.calls, "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", got)
	}
	tot, err1 := z.Total("/srv/gha/docker/active")
	exc, err2 := z.Exclusive("/srv/gha/docker/clones/r1")
	free, err3 := z.Free("/srv/gha/docker")
	if err1 != nil || err2 != nil || err3 != nil || tot != 4317704192 || exc != 172032 || free != 80000000000 {
		t.Fatalf("sizes %d %d %d %v %v %v", tot, exc, free, err1, err2, err3)
	}
	if !z.CapsReferenced() || z.Name() != "zfs" {
		t.Fatal("zfs caps referenced bytes")
	}
}

func TestZFSErrors(t *testing.T) {
	gone := &recExec{fail: map[string]bool{"zfs destroy": true}}
	z := zfsWith(gone)
	_ = z.Check("/srv/gha/docker")
	if err := z.Delete("/srv/gha/docker/clones/r1"); err == nil {
		t.Fatal("other destroy errors surface")
	}
	nf := &ZFS{X: func(name string, args ...string) (string, error) {
		if args[0] == "list" {
			return "tank/gha\t/srv/gha/docker\n", nil
		}
		if args[0] == "destroy" {
			return "", errors.New("cannot open 'tank/gha/clones-r1': dataset does not exist")
		}
		return "", nil
	}}
	_ = nf.Check("/srv/gha/docker")
	if err := nf.Delete("/srv/gha/docker/clones/r1"); err != nil {
		t.Fatalf("absent dataset: %v", err)
	}
	busy := &recExec{fail: map[string]bool{"zfs snapshot": true}}
	zb := zfsWith(busy)
	_ = zb.Check("/srv/gha/docker")
	if err := zb.Snapshot("/srv/gha/docker/active", "/srv/gha/docker/clones/r1", false); err == nil {
		t.Fatal("snapshot failure surfaces")
	}
	bad := &recExec{out: map[string]string{"zfs get": "lots\n"}}
	zz := zfsWith(bad)
	_ = zz.Check("/srv/gha/docker")
	if _, err := zz.Total("/srv/gha/docker/active"); err == nil {
		t.Fatal("unparsable size")
	}
	listFail := &ZFS{X: func(string, ...string) (string, error) { return "", errors.New("no zfs") }}
	if err := listFail.Check("/x"); err == nil {
		t.Fatal("zfs list failing")
	}
}

// Found live: unprivileged zfs create/clone exits 1 although the dataset
// was created; the mount and the quota must still happen.
func TestZFSUnprivilegedCreate(t *testing.T) {
	var calls []string
	z := &ZFS{X: func(name string, args ...string) (string, error) {
		c := name + " " + strings.Join(args, " ")
		calls = append(calls, c)
		switch args[0] {
		case "list":
			return "tank/gha\t/srv/gha/docker\n", nil
		case "clone", "create":
			return "", errors.New(c + ": exit status 1: filesystem successfully created, but it may only be mounted by root")
		}
		return "", nil
	}}
	_ = z.Check("/srv/gha/docker")
	if err := z.Snapshot("/srv/gha/docker/active", "/srv/gha/docker/clones/r1", false); err != nil {
		t.Fatalf("created-but-unmounted is success: %v", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "zfs mount tank/gha/clones-r1") {
		t.Fatalf("mounted explicitly: %v", calls)
	}
	if err := z.Snapshot("", "/srv/gha/docker/empty", false); err != nil {
		t.Fatal(err)
	}
}

// Freeze: an independent copy (send | receive), mounted explicitly.
func TestZFSFreeze(t *testing.T) {
	r := &recExec{}
	z := zfsWith(r)
	var piped []string
	z.Pipe = func(send, recv []string) error {
		piped = append(piped, strings.Join(send, " ")+" | "+strings.Join(recv, " "))
		return errors.New("zfs receive: exit status 1: filesystem successfully created, but it may only be mounted by root")
	}
	_ = z.Check("/srv/gha/docker")
	r.calls = nil
	if err := z.Freeze("/srv/gha/docker/stage/r1", "/srv/gha/docker/latest.new.r1"); err != nil {
		t.Fatal(err)
	}
	want := "zfs send tank/gha/stage-r1@freeze | zfs receive -u -o readonly=on -o mountpoint=/srv/gha/docker/latest.new.r1 tank/gha/latest.new.r1"
	if len(piped) != 1 || piped[0] != want {
		t.Fatalf("pipe: %v", piped)
	}
	if got := strings.Join(r.calls, "\n"); got != "zfs destroy tank/gha/stage-r1@freeze\nzfs snapshot tank/gha/stage-r1@freeze\n"+
		"zfs destroy tank/gha/stage-r1@freeze\nzfs destroy tank/gha/latest.new.r1@freeze\nzfs mount tank/gha/latest.new.r1" {
		t.Fatalf("calls:\n%s", got)
	}
	z.Pipe = func([]string, []string) error { return errors.New("zfs send: broken pipe") }
	if err := z.Freeze("/srv/gha/docker/stage/r1", "/srv/gha/docker/latest.new.r1"); err == nil {
		t.Fatal("a failed copy fails the freeze")
	}
}

// A base with clones is retired (unmounted, renamed) and collected later.
func TestZFSRetire(t *testing.T) {
	var calls []string
	clones := true
	z := &ZFS{Now: func() time.Time { return time.Unix(0, 42) }, X: func(name string, args ...string) (string, error) {
		c := name + " " + strings.Join(args, " ")
		calls = append(calls, c)
		switch {
		case args[0] == "list" && len(args) > 4 && args[4] == "name":
			return "tank/gha/active\n", nil
		case args[0] == "list" && args[3] == "name":
			return "tank/gha\ntank/gha/active\ntank/gha/retired-previous-42\n", nil
		case args[0] == "list":
			return "tank/gha\t/srv/gha/docker\n", nil
		case args[0] == "destroy" && clones:
			return "", errors.New(c + ": cannot destroy: filesystem has dependent clones")
		}
		return "", nil
	}}
	_ = z.Check("/srv/gha/docker")
	calls = nil
	if err := z.Delete("/srv/gha/docker/previous"); err != nil {
		t.Fatalf("retired, not failed: %v", err)
	}
	got := strings.Join(calls, "\n")
	for _, w := range []string{"zfs set mountpoint=none tank/gha/previous", "zfs rename tank/gha/previous tank/gha/retired-previous-42"} {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in\n%s", w, got)
		}
	}
	clones, calls = false, nil
	_ = z.Delete("/srv/gha/docker/clones/r1")
	if !strings.Contains(strings.Join(calls, "\n"), "zfs destroy -r tank/gha/retired-previous-42") {
		t.Fatalf("collected once the clones are gone:\n%s", strings.Join(calls, "\n"))
	}
}

// Rename removes the old mountpoint dir (found live: an empty latest/ left
// behind made Swap rename a dataset that no longer existed).
func TestZFSRenameRemovesOldDir(t *testing.T) {
	dir := t.TempDir()
	r := &recExec{out: map[string]string{"zfs list -H -o name,mountpoint": "tank/gha\t" + dir + "\n"}}
	z := &ZFS{X: r.run}
	if err := z.Check(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "latest"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := z.Rename(filepath.Join(dir, "latest"), filepath.Join(dir, "active")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "latest")); !os.IsNotExist(err) {
		t.Fatal("old mountpoint dir left behind")
	}
}
