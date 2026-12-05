package web_test

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/store"
)

func TestPausedRepositoryIsExcludedFromSyncAll(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	before := env.syncer.count()
	if _, body := env.post(t, "/repos/"+repo.ID+"/pause", url.Values{"csrf": {csrf}}); !strings.Contains(body, "Repository paused") {
		t.Fatalf("pause response missing confirmation: %s", body)
	}

	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos/sync-all", url.Values{"csrf": {csrf}})
	if env.syncer.count() != before {
		t.Fatal("sync-all triggered a sync for a paused repository")
	}

	// Sync now must still work while paused.
	_, body = env.get(t, "/")
	csrf = extractCSRF(t, body)
	env.post(t, "/repos/"+repo.ID+"/sync", url.Values{"csrf": {csrf}})
	env.waitForSync(t)
}

func TestResumeRearmsNextCheck(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	env.waitForSync(t)

	// Simulate the backoff a failed check would leave behind.
	future := time.Now().Add(2 * time.Hour)
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Paused = true
		current.NextCheckAt = future
	}); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	env.post(t, "/repos/"+repo.ID+"/pause", url.Values{"csrf": {csrf}})

	got, _ := env.store.Repo(repo.ID)
	if got.Paused {
		t.Fatal("repository was not resumed")
	}
	if got.NextCheckAt.After(time.Now().Add(time.Minute)) {
		t.Fatalf("resume did not re-arm the schedule: next check %v", got.NextCheckAt)
	}
}

// armLockGate makes the shared fake block its next WithRepoLock call until the
// returned gate is closed, signaling entry through the returned channel. The
// block stands in for a long-running operation so the critical section can be
// observed mid-flight.
func (e *testEnv) armLockGate() (entered, gate chan struct{}) {
	entered = make(chan struct{})
	gate = make(chan struct{})
	e.syncer.lockEntered = entered
	e.syncer.lockGate = gate
	return entered, gate
}

func TestDeleteChangesRecordAndDiskOnlyInsideLock(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	entered, gate := env.armLockGate()

	done := make(chan struct{})
	go func() {
		defer close(done)
		env.post(t, "/repos/"+repo.ID+"/delete", url.Values{"csrf": {csrf}})
	}()

	<-entered
	// The record and the checkout are both untouched until the lock callback
	// runs to completion.
	if _, ok := env.store.Repo(repo.ID); !ok {
		t.Fatal("repository record changed before the locked delete ran")
	}
	if _, err := os.Stat(filepath.Join(repo.Path, "keep.txt")); err != nil {
		t.Fatalf("checkout changed before the locked delete ran: %v", err)
	}

	close(gate)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delete request did not complete after the lock released")
	}
	if len(env.store.Repos()) != 0 {
		t.Fatal("repository was not removed once the lock ran")
	}
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("checkout without the delete-files checkbox was removed: %v", err)
	}
}

func TestDeleteWithFilesChangesRecordAndDiskOnlyInsideLock(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}

	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	entered, gate := env.armLockGate()

	done := make(chan struct{})
	go func() {
		defer close(done)
		env.post(t, "/repos/"+repo.ID+"/delete", url.Values{
			"csrf":         {csrf},
			"delete_files": {"yes"},
		})
	}()

	<-entered
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("checkout removed before the locked delete ran: %v", err)
	}
	close(gate)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delete request did not complete after the lock released")
	}
	if _, err := os.Stat(repo.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkout still exists after locked delete: %v", err)
	}
}

func TestDeleteIsRefusedWhileRepositoryIsBusy(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "Tools")
	if err := os.MkdirAll(repo.Path, 0755); err != nil {
		t.Fatal(err)
	}

	env.syncer.lockBusy = true
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	_, response := env.post(t, "/repos/"+repo.ID+"/delete", url.Values{
		"csrf":         {csrf},
		"delete_files": {"yes"},
	})
	if !strings.Contains(response, "busy") {
		t.Fatalf("busy refusal missing from response: %s", response)
	}
	// An explicit refusal changes nothing: both the record and the disk stay.
	if _, ok := env.store.Repo(repo.ID); !ok {
		t.Fatal("repository record changed despite the refused delete")
	}
	if _, err := os.Stat(repo.Path); err != nil {
		t.Fatalf("checkout changed despite the refused delete: %v", err)
	}
}

func TestPauseIsRefusedWhileRepositoryIsBusy(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	env.syncer.lockBusy = true
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	_, response := env.post(t, "/repos/"+repo.ID+"/pause", url.Values{"csrf": {csrf}})
	if !strings.Contains(response, "busy") {
		t.Fatalf("busy refusal missing from response: %s", response)
	}
	got, _ := env.store.Repo(repo.ID)
	if got.Paused {
		t.Fatal("pause toggle changed despite the refused lock")
	}
}

func TestManualSyncIsRefusedWhileBusy(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	env.syncer.lockBusy = true
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	_, response := env.post(t, "/repos/"+repo.ID+"/sync", url.Values{"csrf": {csrf}})
	if !strings.Contains(response, "already syncing") {
		t.Fatalf("busy refusal missing from response: %s", response)
	}
}

func TestRepairIsRefusedWhileRepositoryIsBusy(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")
	if _, _, err := env.store.Update(repo.ID, func(current *store.Repo) {
		current.Status = "diverged"
	}); err != nil {
		t.Fatal(err)
	}

	env.syncer.lockBusy = true
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	_, response := env.post(t, "/repos/"+repo.ID+"/repair", url.Values{"csrf": {csrf}})
	if !strings.Contains(response, "already syncing") {
		t.Fatalf("busy refusal missing from response: %s", response)
	}
	got, _ := env.store.Repo(repo.ID)
	if got.Status != "diverged" {
		t.Fatal("repair changed the state despite the refused lock")
	}
}

func TestStoppingSchedulerRejectsManualSync(t *testing.T) {
	env := newTestEnv(t)
	env.setupAndLogin(t)
	repo := env.addRepo(t, "")

	env.syncer.requestErr = scheduler.ErrStopping
	_, body := env.get(t, "/")
	csrf := extractCSRF(t, body)
	_, response := env.post(t, "/repos/"+repo.ID+"/sync", url.Values{"csrf": {csrf}})
	if !strings.Contains(response, "shutting down") {
		t.Fatalf("shutdown refusal missing from response: %s", response)
	}
}
