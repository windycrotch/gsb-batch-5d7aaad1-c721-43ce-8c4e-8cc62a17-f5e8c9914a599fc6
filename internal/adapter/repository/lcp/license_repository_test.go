package lcp

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	domain "github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
)

func TestLicenseRepositorySaveFindDelete(t *testing.T) {
	repo := NewLicenseRepository()

	lic := &domain.License{
		ID:            "lic1",
		PublicationID: "pub1",
	}

	err := repo.Save(context.Background(), lic)
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}

	found, err := repo.FindByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}

	if found == nil {
		t.Fatal("expected license")
	}
	if found.Status != domain.StatusReady {
		t.Fatalf("expected default ready status, got %q", found.Status)
	}

	err = repo.Delete(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("delete failed: %v", err)
	}

	found, err = repo.FindByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}

	if found != nil {
		t.Fatal("expected deleted license")
	}
}

func TestPersistentPublicationRepositoryLoadsSavedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "publications.json")

	repo, err := NewPersistentPublicationRepository(path)
	if err != nil {
		t.Fatalf("create persistent repo: %v", err)
	}

	err = repo.Save(context.Background(), &domain.Publication{
		ID:    "pub1",
		Title: "Persistent Book",
	})
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}

	reloaded, err := NewPersistentPublicationRepository(path)
	if err != nil {
		t.Fatalf("reload persistent repo: %v", err)
	}

	found, err := reloaded.FindByID(context.Background(), "pub1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}
	if found == nil || found.Title != "Persistent Book" {
		t.Fatalf("unexpected publication: %#v", found)
	}
}

func TestPersistentLicenseRepositoryLoadsSavedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "licenses.json")

	repo, err := NewPersistentLicenseRepository(path)
	if err != nil {
		t.Fatalf("create persistent repo: %v", err)
	}

	err = repo.Save(context.Background(), &domain.License{
		ID:            "lic1",
		PublicationID: "pub1",
	})
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}

	reloaded, err := NewPersistentLicenseRepository(path)
	if err != nil {
		t.Fatalf("reload persistent repo: %v", err)
	}

	found, err := reloaded.FindByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}
	if found == nil || found.PublicationID != "pub1" {
		t.Fatalf("unexpected license: %#v", found)
	}
}

func TestLicenseRepositoryFindByPublication(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", PublicationID: "pub1"}); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if err := repo.Save(context.Background(), &domain.License{ID: "lic2", PublicationID: "pub2"}); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	publicationID := "pub1"
	items, err := repo.FindByPublication(context.Background(), &publicationID)
	if err != nil {
		t.Fatalf("find by publication failed: %v", err)
	}
	if len(items) != 1 || items[0].ID != "lic1" {
		t.Fatalf("unexpected filtered licenses: %+v", items)
	}

	all, err := repo.FindByPublication(context.Background(), nil)
	if err != nil {
		t.Fatalf("find all by publication failed: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected two licenses, got %d", len(all))
	}
}

func TestRevokeTransitionsReadyToRevoked(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	lic, err := repo.Revoke(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}
	if lic.Status != domain.StatusRevoked {
		t.Fatalf("expected revoked, got %q", lic.Status)
	}

	stored, err := repo.FindByID(context.Background(), "lic1")
	if err != nil || stored == nil || stored.Status != domain.StatusRevoked {
		t.Fatalf("expected persisted revoked license, got %+v err=%v", stored, err)
	}
}

func TestRevokeIsIdempotentAndReportsAlreadyRevoked(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	if _, err := repo.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("first Revoke failed: %v", err)
	}
	_, err := repo.Revoke(context.Background(), "lic1")
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("expected ErrLicenseRevoked on duplicate, got %v", err)
	}
	stored, _ := repo.FindByID(context.Background(), "lic1")
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("status must stay revoked, got %q", stored.Status)
	}
}

func TestRevokeUnknownLicenseReturnsNotFound(t *testing.T) {
	repo := NewLicenseRepository()
	_, err := repo.Revoke(context.Background(), "missing")
	if !errors.Is(err, domain.ErrLicenseNotFound) {
		t.Fatalf("expected ErrLicenseNotFound, got %v", err)
	}
}

func TestUpdateEndDateOnlyAppliesToReadyLicense(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	updated, err := repo.UpdateEndDate(context.Background(), "lic1", &end)
	if err != nil {
		t.Fatalf("UpdateEndDate failed: %v", err)
	}
	if updated.EndDate == nil || !updated.EndDate.Equal(end) {
		t.Fatal("expected end date to be updated")
	}

	if _, err := repo.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	replacement := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = repo.UpdateEndDate(context.Background(), "lic1", &replacement)
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("expected ErrLicenseRevoked, got %v", err)
	}
	stored, _ := repo.FindByID(context.Background(), "lic1")
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("status must remain revoked, got %q", stored.Status)
	}
	if stored.EndDate == nil || !stored.EndDate.Equal(end) {
		t.Fatal("revoked license end date must not change")
	}
}

func TestSaveCannotRevertRevokedLicense(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if _, err := repo.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady})
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("expected Save of a ready copy over revoked to fail, got %v", err)
	}
	stored, _ := repo.FindByID(context.Background(), "lic1")
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("terminal revoked state must be preserved, got %q", stored.Status)
	}
}

func TestFindByIDReturnsDetachedCopy(t *testing.T) {
	repo := NewLicenseRepository()
	end := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", EndDate: &end}); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	found, err := repo.FindByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}
	tampered := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	found.EndDate = &tampered
	found.Status = domain.StatusRevoked

	again, _ := repo.FindByID(context.Background(), "lic1")
	if again.Status != domain.StatusReady {
		t.Fatalf("mutating a returned license must not affect the repository, got status %q", again.Status)
	}
	if again.EndDate == nil || !again.EndDate.Equal(end) {
		t.Fatalf("repository end date must be unchanged, got %v", again.EndDate)
	}
}

func TestConcurrentRevokeAndUpdateConvergesToRevoked(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	const goroutines = 64
	var wg sync.WaitGroup
	var updateMu sync.Mutex
	var updateOK, updateRejected int
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		if i%2 == 0 {
			go func() {
				defer wg.Done()
				_, _ = repo.Revoke(context.Background(), "lic1")
			}()
		} else {
			go func() {
				defer wg.Done()
				_, err := repo.UpdateEndDate(context.Background(), "lic1", &end)
				updateMu.Lock()
				if errors.Is(err, domain.ErrLicenseRevoked) {
					updateRejected++
				} else if err == nil {
					updateOK++
				}
				updateMu.Unlock()
			}()
		}
	}
	wg.Wait()

	stored, _ := repo.FindByID(context.Background(), "lic1")
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("final state must be revoked, got %q", stored.Status)
	}
	// Once revocation is visible every later update must be rejected; no
	// update is ever allowed to land on a revoked license.
	if updateOK+updateRejected != goroutines/2 {
		t.Fatalf("every update attempt must resolve, got ok=%d rejected=%d", updateOK, updateRejected)
	}
	if updateRejected == 0 {
		t.Fatal("expected at least one update to be rejected after the revoke")
	}
	if stored.EndDate != nil && updateOK == 0 && stored.EndDate.Equal(end) {
		t.Fatal("no update succeeded but end date changed")
	}
}

func TestConcurrentRevokesTransitionExactlyOnce(t *testing.T) {
	repo := NewLicenseRepository()
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	const goroutines = 64
	var wg sync.WaitGroup
	var success, alreadyRevoked, other int
	var mu sync.Mutex
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.Revoke(context.Background(), "lic1")
			mu.Lock()
			switch {
			case err == nil:
				success++
			case errors.Is(err, domain.ErrLicenseRevoked):
				alreadyRevoked++
			default:
				other++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if success != 1 {
		t.Fatalf("exactly one revoke may transition state, got success=%d", success)
	}
	if alreadyRevoked != goroutines-1 {
		t.Fatalf("remaining revokes must report already revoked, got %d", alreadyRevoked)
	}
	if other != 0 {
		t.Fatalf("unexpected errors: %d", other)
	}
}

func TestPersistentRevocationSurvivesRestartAndStaysIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "licenses.json")

	repo, err := NewPersistentLicenseRepository(path)
	if err != nil {
		t.Fatalf("create persistent repo: %v", err)
	}
	if err := repo.Save(context.Background(), &domain.License{ID: "lic1", PublicationID: "pub1", Status: domain.StatusReady}); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if _, err := repo.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	// Simulate a process restart by reloading the repository from disk.
	reloaded, err := NewPersistentLicenseRepository(path)
	if err != nil {
		t.Fatalf("reload persistent repo: %v", err)
	}
	found, err := reloaded.FindByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("find failed: %v", err)
	}
	if found == nil || found.Status != domain.StatusRevoked {
		t.Fatalf("revoked state must survive restart, got %+v", found)
	}

	// Revoking again after restart must not perform a second transition.
	_, err = reloaded.Revoke(context.Background(), "lic1")
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("post-restart duplicate revoke must report already revoked, got %v", err)
	}

	// End date adjustments remain blocked after restart.
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	_, err = reloaded.UpdateEndDate(context.Background(), "lic1", &end)
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("post-restart update must be rejected, got %v", err)
	}

	// A plain save must not resurrect the license into ready.
	err = reloaded.Save(context.Background(), &domain.License{ID: "lic1", PublicationID: "pub1", Status: domain.StatusReady})
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("post-restart save must not revert revoked state, got %v", err)
	}

	// And a second restart still shows revoked.
	reloadedAgain, err := NewPersistentLicenseRepository(path)
	if err != nil {
		t.Fatalf("second reload failed: %v", err)
	}
	again, _ := reloadedAgain.FindByID(context.Background(), "lic1")
	if again == nil || again.Status != domain.StatusRevoked {
		t.Fatalf("revoked state must survive multiple restarts, got %+v", again)
	}
}
