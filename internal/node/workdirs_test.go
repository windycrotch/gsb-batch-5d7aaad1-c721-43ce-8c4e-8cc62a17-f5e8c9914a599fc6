package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"imece/internal/proto"
)

func TestTheWorkFoldersNoJobUsesAreRemoved(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	root := filepath.Join(worker.dir, "work")

	// mkWork puts a file in a work folder, as a clone would.
	mkWork := func(name string) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "repo"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "repo", "big"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	exists := func(dir string) bool { _, err := os.Stat(dir); return err == nil }
	sweep := func() {
		t.Helper()
		if _, err := worker.SweepWork(); err != nil {
			t.Fatal(err)
		}
	}

	submitOne(t, owner, worker, "accepted")
	if _, err := owner.Accept("accepted"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the acceptance", func() bool { return jobStatus(t, worker, "accepted") == JobAccepted })
	// A rejected task goes back to the queue; the job is set by hand so that
	// the worker does not take it again here.
	submitOne(t, owner, worker, "rejected")
	js, _ := worker.jobs(`task_id=?`, "rejected")
	worker.setJob(js[0], JobRejected, "again", 0, 0)
	submitOne(t, owner, worker, "delivered")
	post(t, owner, proto.TaskSpec{ID: "running", Title: "running"})
	if j := next(t, worker); j == nil || j.Grant.Task.ID != "running" {
		t.Fatalf("job: %+v", j)
	}

	accepted := mkWork(filepath.Base(worker.WorkDir(owner.Key(), "accepted")))
	rejected := mkWork(filepath.Base(worker.WorkDir(owner.Key(), "rejected")))
	delivered := mkWork(filepath.Base(worker.WorkDir(owner.Key(), "delivered")))
	running := mkWork(filepath.Base(worker.WorkDir(owner.Key(), "running")))
	orphan := mkWork("0123456789abcdef-gone")
	leftover := mkWork(trashPrefix + "old")

	sweep()
	for dir, want := range map[string]bool{accepted: false, rejected: true, delivered: true, running: true, orphan: false, leftover: false} {
		if exists(dir) != want {
			t.Errorf("%s: kept %v, want %v", filepath.Base(dir), exists(dir), want)
		}
	}

	// A rejected job not taken again for WorkKeep: its folder goes too.
	nw.clock.add(WorkKeep + time.Hour)
	sweep()
	if exists(rejected) || !exists(delivered) || !exists(running) {
		t.Errorf("after %v: rejected %v, delivered %v, running %v", WorkKeep, exists(rejected), exists(delivered), exists(running))
	}
	if es, _ := os.ReadDir(root); len(es) != 2 {
		t.Errorf("work folder holds %d entries, want 2", len(es))
	}
}

func TestASweepWithNoWorkFolderDoesNothing(t *testing.T) {
	nw := newNetwork(t)
	if n, err := nw.founder.SweepWork(); n != 0 || err != nil {
		t.Fatalf("sweep: %d %v", n, err)
	}
}

// clone makes a git repository at dir with url as its origin, a .gitignore
// that ignores Library/ and the given files.
func clone(t *testing.T, dir, url string, files ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "--quiet"}, {"config", "remote.origin.url", url}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for _, f := range append(files, ".gitignore") {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		body := "cache"
		if f == ".gitignore" {
			body = "/Library/\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestANewCloneTakesTheIgnoredFilesOfTheLastOne(t *testing.T) {
	const url = "https://example.com/game.git"
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	repoOf := func(task string) string { return filepath.Join(worker.WorkDir(owner.Key(), task), "repo") }
	has := func(task string) bool {
		_, err := os.Stat(filepath.Join(repoOf(task), "Library", "cache"))
		return err == nil
	}
	take := func(task string) {
		t.Helper()
		post(t, owner, proto.TaskSpec{ID: task, Title: task})
		if j := next(t, worker); j == nil || j.Grant.Task.ID != task {
			t.Fatalf("job: %+v", j)
		}
	}
	end := func(task string) {
		t.Helper()
		if _, err := worker.Submit(context.Background(), owner.Key(), task, Result{Summary: "done"}); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Accept(task); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the acceptance of "+task, func() bool { return jobStatus(t, worker, task) == JobAccepted })
	}

	// A waits on its owner; B, a new clone, takes A's Library.
	submitOne(t, owner, worker, "a")
	clone(t, repoOf("a"), url, "Library/cache")
	take("b")
	clone(t, repoOf("b"), url)
	moved, err := worker.CarryIgnored(owner.Key(), "b", repoOf("b"), url)
	if err != nil || len(moved) != 1 || moved[0] != "Library/" || !has("b") || has("a") {
		t.Fatalf("from a waiting job: %q %v; b %v, a %v", moved, err, has("b"), has("a"))
	}

	// B ends: its clone is kept as the seed, and C takes it from there.
	end("b")
	nw.clock.add(time.Minute)
	if _, err := worker.SweepWork(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(worker.WorkDir(owner.Key(), "b")); err == nil {
		t.Fatal("the folder of the ended job is still there")
	}
	take("c")
	clone(t, repoOf("c"), url)
	if moved, err := worker.CarryIgnored(owner.Key(), "c", repoOf("c"), url); err != nil || len(moved) != 1 || !has("c") {
		t.Fatalf("from the seed: %q %v", moved, err)
	}
	if _, err := worker.SweepWork(); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(filepath.Join(worker.dir, "work", seedsDir)); len(es) != 0 {
		t.Fatalf("the spent seed is still there: %v", es)
	}

	// Another repository takes nothing.
	end("c")
	take("d")
	clone(t, repoOf("d"), "https://example.com/other.git")
	if moved, err := worker.CarryIgnored(owner.Key(), "d", repoOf("d"), "https://example.com/other.git"); err != nil || len(moved) != 0 {
		t.Fatalf("from another repository: %q %v", moved, err)
	}
}

func TestASeedNotTakenForSeedKeepGoes(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	submitOne(t, owner, worker, "a")
	clone(t, filepath.Join(worker.WorkDir(owner.Key(), "a"), "repo"), "https://example.com/game.git", "Library/cache")
	js, _ := worker.jobs(`task_id=?`, "a")
	worker.setJob(js[0], JobAccepted, "", 0, 0)
	if _, err := worker.SweepWork(); err != nil {
		t.Fatal(err)
	}
	seeds := filepath.Join(worker.dir, "work", seedsDir)
	if es, _ := os.ReadDir(seeds); len(es) != 1 {
		t.Fatalf("seeds: %v", es)
	}
	nw.clock.add(SeedKeep + time.Hour)
	if _, err := worker.SweepWork(); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(seeds); len(es) != 0 {
		t.Fatalf("seeds after %v: %v", SeedKeep, es)
	}
}
