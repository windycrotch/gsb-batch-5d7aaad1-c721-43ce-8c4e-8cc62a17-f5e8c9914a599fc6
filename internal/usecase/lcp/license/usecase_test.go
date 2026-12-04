// internal/usecase/lcp/license/usecase_test.go
package license

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/amirhdev/ebook-lcp-server/internal/auth"
	userdomain "github.com/amirhdev/ebook-lcp-server/internal/domain"
	domain "github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
	"github.com/amirhdev/ebook-lcp-server/internal/webhook"
)

// fakeLicenseRepo is a concurrency-safe in-memory implementation of the full
// license repository interface, including the conditional lifecycle methods.
type fakeLicenseRepo struct {
	mu       sync.Mutex
	licenses map[string]*domain.License
	saves    int
}

func newFakeLicenseRepo() *fakeLicenseRepo {
	return &fakeLicenseRepo{licenses: make(map[string]*domain.License)}
}

func (r *fakeLicenseRepo) seed(lic *domain.License) *domain.License {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored := *lic
	if stored.Status == "" {
		stored.Status = domain.StatusReady
	}
	r.licenses[lic.ID] = &stored
	return &stored
}

func (r *fakeLicenseRepo) Save(_ context.Context, lic *domain.License) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saves++
	status := lic.Status
	if status == "" {
		status = domain.StatusReady
	}
	stored := *lic
	stored.Status = status
	r.licenses[lic.ID] = &stored
	return nil
}

func (r *fakeLicenseRepo) FindByID(_ context.Context, id string) (*domain.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lic, ok := r.licenses[id]
	if !ok {
		return nil, nil
	}
	copy := *lic
	return &copy, nil
}

func (r *fakeLicenseRepo) FindByPublication(_ context.Context, publicationID *string) ([]*domain.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]*domain.License, 0, len(r.licenses))
	for _, lic := range r.licenses {
		if publicationID == nil || lic.PublicationID == *publicationID {
			copy := *lic
			result = append(result, &copy)
		}
	}
	return result, nil
}

func (r *fakeLicenseRepo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.licenses, id)
	return nil
}

func (r *fakeLicenseRepo) Revoke(_ context.Context, id string) (*domain.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lic, ok := r.licenses[id]
	if !ok {
		return nil, domain.ErrLicenseNotFound
	}
	if lic.Status == domain.StatusRevoked {
		copy := *lic
		return &copy, domain.ErrLicenseRevoked
	}
	lic.Status = domain.StatusRevoked
	copy := *lic
	return &copy, nil
}

func (r *fakeLicenseRepo) UpdateEndDate(_ context.Context, id string, endDate *time.Time) (*domain.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lic, ok := r.licenses[id]
	if !ok {
		return nil, domain.ErrLicenseNotFound
	}
	if lic.Status == domain.StatusRevoked {
		copy := *lic
		return &copy, domain.ErrLicenseRevoked
	}
	lic.EndDate = endDate
	copy := *lic
	return &copy, nil
}

func (r *fakeLicenseRepo) status(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lic, ok := r.licenses[id]; ok {
		return lic.Status
	}
	return ""
}

type fakePublicationRepo struct {
	pub *domain.Publication
}

func (r *fakePublicationRepo) Save(_ context.Context, pub *domain.Publication) error {
	r.pub = pub
	return nil
}

func (r *fakePublicationRepo) FindAll(_ context.Context) ([]*domain.Publication, error) {
	if r.pub == nil {
		return nil, nil
	}
	return []*domain.Publication{r.pub}, nil
}

func (r *fakePublicationRepo) FindByID(_ context.Context, id string) (*domain.Publication, error) {
	if r.pub != nil && r.pub.ID == id {
		return r.pub, nil
	}
	return nil, nil
}

type fakeUserRepo struct{}

func (r *fakeUserRepo) Ensure(_ context.Context, _ *userdomain.User) error {
	return nil
}

type fakeLCPService struct {
	mu        sync.Mutex
	generated *domain.License
	revoked   []string
	revokeErr error
}

func (s *fakeLCPService) GenerateLicense(_ context.Context, lic *domain.License) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generated = lic
	lic.LCPL = "fake-lcpl"
	return nil
}

func (s *fakeLCPService) RevokeLicense(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revokeErr != nil {
		return s.revokeErr
	}
	s.revoked = append(s.revoked, id)
	return nil
}

func (s *fakeLCPService) revokeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.revoked)
}

type fakeWebhookPublisher struct {
	mu     sync.Mutex
	events []webhook.Event
}

func (p *fakeWebhookPublisher) Publish(_ context.Context, event webhook.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *fakeWebhookPublisher) countByType(eventType string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, event := range p.events {
		if event.Type == eventType {
			count++
		}
	}
	return count
}

type recordingAudit struct {
	mu      sync.Mutex
	records []string
}

func (a *recordingAudit) Record(_ context.Context, action, _, resourceID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, action+":"+resourceID)
	return nil
}

func (a *recordingAudit) countByAction(action string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	count := 0
	for _, record := range a.records {
		if len(record) >= len(action) && record[:len(action)] == action {
			count++
		}
	}
	return count
}

func newTestUsecase(repo *fakeLicenseRepo) (*licenseUsecase, *fakeLCPService, *fakeWebhookPublisher, *recordingAudit) {
	lcpSvc := &fakeLCPService{}
	hooks := &fakeWebhookPublisher{}
	audit := &recordingAudit{}
	uc := &licenseUsecase{
		repo:  repo,
		lcp:   lcpSvc,
		hooks: hooks,
		audit: audit,
	}
	return uc, lcpSvc, hooks, audit
}

func TestCreateRejectsInvalidInput(t *testing.T) {
	uc := &licenseUsecase{}

	_, err := uc.Create(context.Background(), nil)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestGetByIDAndPublication(t *testing.T) {
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", PublicationID: "pub1"})

	uc := &licenseUsecase{repo: repo}

	lic, err := uc.GetByID(context.Background(), "lic1")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if lic == nil {
		t.Fatal("expected license")
	}

	pubID := "pub1"
	list, err := uc.GetByPublication(context.Background(), &pubID)
	if err != nil {
		t.Fatalf("GetByPublication failed: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 license, got %d", len(list))
	}
}

func TestCreateGeneratesAndSavesLicense(t *testing.T) {
	printRight := 10
	copyRight := 5

	licenseRepo := newFakeLicenseRepo()
	pubRepo := &fakePublicationRepo{
		pub: &domain.Publication{
			ID:         "pub1",
			Title:      "Book",
			Status:     "active",
			RightPrint: &printRight,
			RightCopy:  &copyRight,
		},
	}
	lcpSvc := &fakeLCPService{}
	hooks := &fakeWebhookPublisher{}

	uc := &licenseUsecase{
		repo:    licenseRepo,
		pubs:    pubRepo,
		users:   &fakeUserRepo{},
		lcp:     lcpSvc,
		baseURL: "http://localhost",
		hooks:   hooks,
	}

	lic, err := uc.Create(context.Background(), &domain.LicenseInput{
		PublicationID: "pub1",
		UserID:        "user1",
		Passphrase:    "secret",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if lic.ID == "" {
		t.Fatal("expected license ID")
	}
	if lic.Status != domain.StatusReady {
		t.Fatalf("expected new license to be ready, got %q", lic.Status)
	}
	if lic.PublicationURL != "http://localhost/publications/pub1/content" {
		t.Fatalf("unexpected publication URL: %s", lic.PublicationURL)
	}
	if lic.RightPrint == nil || *lic.RightPrint != printRight {
		t.Fatal("expected right print inherited from publication")
	}
	if lic.RightCopy == nil || *lic.RightCopy != copyRight {
		t.Fatal("expected right copy inherited from publication")
	}
	if lcpSvc.generated == nil {
		t.Fatal("expected LCP service to generate license")
	}
	if got := hooks.countByType(webhook.EventLicenseCreated); got != 1 {
		t.Fatalf("expected exactly one license.created webhook, got %d", got)
	}

	stored, err := licenseRepo.FindByID(context.Background(), lic.ID)
	if err != nil || stored == nil || stored.Status != domain.StatusReady {
		t.Fatalf("expected persisted ready license, got %+v err=%v", stored, err)
	}
}

func TestRevokeTransitionsToTerminalStateAndEmitsSideEffectsOnce(t *testing.T) {
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", Status: domain.StatusReady})
	uc, lcpSvc, hooks, audit := newTestUsecase(repo)

	if err := uc.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}
	if got := repo.status("lic1"); got != domain.StatusRevoked {
		t.Fatalf("expected revoked status, got %q", got)
	}
	if lcpSvc.revokeCount() != 1 {
		t.Fatalf("expected one status server revocation, got %d", lcpSvc.revokeCount())
	}
	if got := hooks.countByType(webhook.EventLicenseRevoked); got != 1 {
		t.Fatalf("expected one license.revoked event, got %d", got)
	}
	if got := audit.countByAction("license.revoked"); got != 1 {
		t.Fatalf("expected one license.revoked audit record, got %d", got)
	}

	// A repeated revocation must succeed idempotently without side effects.
	if err := uc.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("duplicate Revoke should succeed, got %v", err)
	}
	if got := repo.status("lic1"); got != domain.StatusRevoked {
		t.Fatalf("status must stay revoked, got %q", got)
	}
	if lcpSvc.revokeCount() != 1 {
		t.Fatalf("duplicate revoke must not call status server again, got %d", lcpSvc.revokeCount())
	}
	if got := hooks.countByType(webhook.EventLicenseRevoked); got != 1 {
		t.Fatalf("duplicate revoke must not re-emit event, got %d", got)
	}
	if got := audit.countByAction("license.revoked"); got != 1 {
		t.Fatalf("duplicate revoke must not re-record audit, got %d", got)
	}
}

func TestRevokeUnknownLicenseReturnsNotFound(t *testing.T) {
	repo := newFakeLicenseRepo()
	uc, _, _, _ := newTestUsecase(repo)

	err := uc.Revoke(context.Background(), "missing")
	if !errors.Is(err, domain.ErrLicenseNotFound) {
		t.Fatalf("expected ErrLicenseNotFound, got %v", err)
	}
}

func TestUpdateEndDatePersistsLoanExtensionForReadyLicense(t *testing.T) {
	start := mustParseTime(t, "2026-05-01T00:00:00Z")
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", StartDate: &start, Status: domain.StatusReady})
	uc, _, _, audit := newTestUsecase(repo)
	end := mustParseTime(t, "2026-05-31T00:00:00Z")

	lic, err := uc.UpdateEndDate(context.Background(), "lic1", &end)
	if err != nil {
		t.Fatalf("UpdateEndDate failed: %v", err)
	}
	if lic.EndDate == nil || !lic.EndDate.Equal(end) {
		t.Fatal("expected updated end date")
	}
	if lic.Status != domain.StatusReady {
		t.Fatalf("ready license must stay ready, got %q", lic.Status)
	}
	if got := audit.countByAction("license.extended"); got != 1 {
		t.Fatalf("expected one license.extended audit record, got %d", got)
	}
}

func TestUpdateEndDateRejectedAfterRevoke(t *testing.T) {
	repo := newFakeLicenseRepo()
	originalEnd := mustParseTime(t, "2026-05-10T00:00:00Z")
	repo.seed(&domain.License{ID: "lic1", Status: domain.StatusReady, EndDate: &originalEnd})
	uc, _, _, _ := newTestUsecase(repo)

	if err := uc.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	newEnd := mustParseTime(t, "2026-12-31T00:00:00Z")
	_, err := uc.UpdateEndDate(context.Background(), "lic1", &newEnd)
	if !errors.Is(err, domain.ErrLicenseRevoked) {
		t.Fatalf("expected ErrLicenseRevoked, got %v", err)
	}

	stored, _ := repo.FindByID(context.Background(), "lic1")
	if stored.Status != domain.StatusRevoked {
		t.Fatalf("persisted status must remain revoked, got %q", stored.Status)
	}
	if stored.EndDate == nil || !stored.EndDate.Equal(originalEnd) {
		t.Fatal("end date must not change on a rejected update")
	}
}

func TestConcurrentRevokeAndUpdateConvergesToRevoked(t *testing.T) {
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", Status: domain.StatusReady})
	uc, lcpSvc, hooks, audit := newTestUsecase(repo)

	newEnd := mustParseTime(t, "2026-12-31T00:00:00Z")

	const goroutines = 32
	var wg sync.WaitGroup
	var updateErrors []error
	var updateMu sync.Mutex

	// Half the goroutines revoke, the other half try to extend the loan.
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		if i%2 == 0 {
			go func() {
				defer wg.Done()
				_ = uc.Revoke(context.Background(), "lic1")
			}()
		} else {
			go func() {
				defer wg.Done()
				_, err := uc.UpdateEndDate(context.Background(), "lic1", &newEnd)
				updateMu.Lock()
				updateErrors = append(updateErrors, err)
				updateMu.Unlock()
			}()
		}
	}
	wg.Wait()

	if got := repo.status("lic1"); got != domain.StatusRevoked {
		t.Fatalf("final state must converge to revoked, got %q", got)
	}
	if lcpSvc.revokeCount() != 1 {
		t.Fatalf("exactly one status server revocation allowed, got %d", lcpSvc.revokeCount())
	}
	if got := hooks.countByType(webhook.EventLicenseRevoked); got != 1 {
		t.Fatalf("exactly one license.revoked event allowed, got %d", got)
	}
	if got := audit.countByAction("license.revoked"); got != 1 {
		t.Fatalf("exactly one revoke audit record allowed, got %d", got)
	}

	updateAttempts := 0
	updateSuccesses := 0
	for _, err := range updateErrors {
		updateAttempts++
		if err == nil {
			updateSuccesses++
		} else if !errors.Is(err, domain.ErrLicenseRevoked) {
			t.Fatalf("unexpected update error: %v", err)
		}
	}
	if updateAttempts == 0 {
		t.Fatal("expected concurrent update attempts")
	}
	if updateSuccesses > 0 {
		// If an update won the race it must have happened before the revoke;
		// the revoked state still wins and no update may follow it.
		stored, _ := repo.FindByID(context.Background(), "lic1")
		if stored.Status != domain.StatusRevoked {
			t.Fatal("revoked state was overwritten by a concurrent update")
		}
	}
}

func TestConcurrentDuplicateRevokesEmitSideEffectsOnce(t *testing.T) {
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", Status: domain.StatusReady})
	uc, lcpSvc, hooks, audit := newTestUsecase(repo)

	const goroutines = 32
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := uc.Revoke(context.Background(), "lic1"); err != nil {
				t.Errorf("concurrent revoke returned error: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := repo.status("lic1"); got != domain.StatusRevoked {
		t.Fatalf("expected revoked, got %q", got)
	}
	if lcpSvc.revokeCount() != 1 {
		t.Fatalf("expected one status server call, got %d", lcpSvc.revokeCount())
	}
	if got := hooks.countByType(webhook.EventLicenseRevoked); got != 1 {
		t.Fatalf("expected one event, got %d", got)
	}
	if got := audit.countByAction("license.revoked"); got != 1 {
		t.Fatalf("expected one audit record, got %d", got)
	}
}

func mustParseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestGetByIDHidesOtherTenant(t *testing.T) {
	repo := newFakeLicenseRepo()
	repo.seed(&domain.License{ID: "lic1", TenantID: "tenant-b"})
	uc := &licenseUsecase{repo: repo}
	ctx := auth.WithClaims(context.Background(), &auth.Claims{TenantID: "tenant-a"})

	lic, err := uc.GetByID(ctx, "lic1")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if lic != nil {
		t.Fatal("expected license from another tenant to be hidden")
	}
}
