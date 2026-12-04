package license

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	auditrepo "github.com/amirhdev/ebook-lcp-server/internal/adapter/repository/audit"
	lcprepo "github.com/amirhdev/ebook-lcp-server/internal/adapter/repository/lcp"
	auditservice "github.com/amirhdev/ebook-lcp-server/internal/audit"
	domain "github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
	lcplicense "github.com/amirhdev/ebook-lcp-server/internal/lcp/license"
	"github.com/amirhdev/ebook-lcp-server/internal/webhook"
)

// countingPublisher counts events by type across simulated restarts.
type countingPublisher struct {
	mu     sync.Mutex
	events []webhook.Event
}

func (p *countingPublisher) Publish(_ context.Context, event webhook.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *countingPublisher) revokedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, event := range p.events {
		if event.Type == webhook.EventLicenseRevoked {
			count++
		}
	}
	return count
}

// TestLifecycleAcrossRestartWithFileRepository drives the real wiring used in
// production when DATA_DIR is set: persistent JSON license and audit stores,
// the concrete LCP service, and the license use case. It proves that a
// revocation survives a process restart, stays rejected for end date updates,
// and that the revoked event plus audit record are produced exactly once even
// when revocation is retried after the restart.
func TestLifecycleAcrossRestartWithFileRepository(t *testing.T) {
	dataDir := t.TempDir()
	licensePath := filepath.Join(dataDir, "licenses.json")
	auditPath := filepath.Join(dataDir, "audit.json")

	publisher := &countingPublisher{}

	// --- First "process": create a ready license and revoke it. ---
	licRepo, err := lcprepo.NewPersistentLicenseRepository(licensePath)
	if err != nil {
		t.Fatalf("license repository: %v", err)
	}
	auditRepository, err := auditrepo.NewPersistentRepository(auditPath)
	if err != nil {
		t.Fatalf("audit repository: %v", err)
	}
	auditSvc := auditservice.NewService(auditRepository)
	// Empty status URL keeps the concrete service's revoke call a local no-op.
	lcpSrv := lcplicense.NewService("", "", "", "", "", "", "")
	uc := NewLicenseUsecase(licRepo, nil, nil, nil, lcpSrv, "http://localhost", publisher, auditSvc)

	lic, err := uc.Create(context.Background(), &domain.LicenseInput{
		PublicationID: "pub1",
		UserID:        "user1",
		Passphrase:    "secret",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if lic.Status != domain.StatusReady {
		t.Fatalf("new license must default to ready, got %q", lic.Status)
	}

	// A normal extension still works on a ready license.
	extended := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, err := uc.UpdateEndDate(context.Background(), lic.ID, &extended); err != nil {
		t.Fatalf("ready license extension failed: %v", err)
	}

	if err := uc.Revoke(context.Background(), lic.ID); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}
	if err := uc.Revoke(context.Background(), lic.ID); err != nil {
		t.Fatalf("duplicate Revoke must stay successful: %v", err)
	}

	// Updates are blocked while revoked and the stored end date is untouched.
	later := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := uc.UpdateEndDate(context.Background(), lic.ID, &later); err == nil {
		t.Fatal("expected end date update on revoked license to fail")
	}
	stored, err := licRepo.FindByID(context.Background(), lic.ID)
	if err != nil || stored == nil {
		t.Fatalf("FindByID failed: %v", err)
	}
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("expected revoked before restart, got %q", stored.Status)
	}
	if stored.EndDate == nil || !stored.EndDate.Equal(extended) {
		t.Fatalf("rejected update must not change end date, got %v", stored.EndDate)
	}

	// --- Simulate a process restart by rebuilding every component. ---
	reloadedLicRepo, err := lcprepo.NewPersistentLicenseRepository(licensePath)
	if err != nil {
		t.Fatalf("reload license repository: %v", err)
	}
	reloadedAuditRepo, err := auditrepo.NewPersistentRepository(auditPath)
	if err != nil {
		t.Fatalf("reload audit repository: %v", err)
	}
	reloadedAuditSvc := auditservice.NewService(reloadedAuditRepo)
	reloadedUc := NewLicenseUsecase(reloadedLicRepo, nil, nil, nil,
		lcplicense.NewService("", "", "", "", "", "", ""), "http://localhost", publisher, reloadedAuditSvc)

	reloaded, err := reloadedUc.GetByID(context.Background(), lic.ID)
	if err != nil {
		t.Fatalf("GetByID after restart failed: %v", err)
	}
	if reloaded == nil || reloaded.Status != domain.StatusRevoked {
		t.Fatalf("revoked state must survive restart, got %+v", reloaded)
	}

	// Revoking again after restart must succeed idempotently without any new
	// event or audit record.
	if err := reloadedUc.Revoke(context.Background(), lic.ID); err != nil {
		t.Fatalf("post-restart Revoke failed: %v", err)
	}
	if _, err := reloadedUc.UpdateEndDate(context.Background(), lic.ID, &later); err == nil {
		t.Fatal("post-restart end date update must remain blocked")
	}

	afterRestart, err := reloadedLicRepo.FindByID(context.Background(), lic.ID)
	if err != nil || afterRestart.Status != domain.StatusRevoked {
		t.Fatalf("state must stay revoked after restart operations, got %+v err=%v", afterRestart, err)
	}

	if got := publisher.revokedCount(); got != 1 {
		t.Fatalf("license.revoked event must be emitted exactly once, got %d", got)
	}

	entries, err := reloadedAuditRepo.FindRecent(context.Background(), 0)
	if err != nil {
		t.Fatalf("FindRecent failed: %v", err)
	}
	revokeAudits := 0
	extendAudits := 0
	createAudits := 0
	for _, entry := range entries {
		switch entry.Action {
		case "license.revoked":
			revokeAudits++
		case "license.extended":
			extendAudits++
		case "license.created":
			createAudits++
		}
	}
	if revokeAudits != 1 {
		t.Fatalf("exactly one license.revoked audit record allowed across restarts, got %d", revokeAudits)
	}
	if extendAudits != 1 {
		t.Fatalf("expected the one ready-state extension to be audited, got %d", extendAudits)
	}
	if createAudits != 1 {
		t.Fatalf("expected one license.created audit record, got %d", createAudits)
	}
}
