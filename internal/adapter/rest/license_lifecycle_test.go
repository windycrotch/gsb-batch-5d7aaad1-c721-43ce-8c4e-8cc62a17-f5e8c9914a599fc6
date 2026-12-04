package rest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
)

// statefulLicenseUsecase is a minimal in-memory use case that models the real
// lifecycle rules closely enough for HTTP-level concurrency tests: revoke is
// idempotent and updates are rejected once the license is revoked.
type statefulLicenseUsecase struct {
	mu       sync.Mutex
	licenses map[string]*lcp.License
}

func newStatefulLicenseUsecase() *statefulLicenseUsecase {
	return &statefulLicenseUsecase{licenses: make(map[string]*lcp.License)}
}

func (u *statefulLicenseUsecase) Create(context.Context, *lcp.LicenseInput) (*lcp.License, error) {
	return nil, nil
}

func (u *statefulLicenseUsecase) GetByID(_ context.Context, id string) (*lcp.License, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	lic, ok := u.licenses[id]
	if !ok {
		return nil, nil
	}
	copy := *lic
	return &copy, nil
}

func (u *statefulLicenseUsecase) GetByPublication(_ context.Context, _ *string) ([]*lcp.License, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]*lcp.License, 0, len(u.licenses))
	for _, lic := range u.licenses {
		copy := *lic
		out = append(out, &copy)
	}
	return out, nil
}

func (u *statefulLicenseUsecase) UpdateEndDate(_ context.Context, id string, endDate *time.Time) (*lcp.License, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	lic, ok := u.licenses[id]
	if !ok {
		return nil, lcp.ErrLicenseNotFound
	}
	if lic.Status == lcp.StatusRevoked {
		copy := *lic
		return &copy, lcp.ErrLicenseRevoked
	}
	lic.EndDate = endDate
	copy := *lic
	return &copy, nil
}

func (u *statefulLicenseUsecase) Revoke(_ context.Context, id string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.licenses[id]; !ok {
		return lcp.ErrLicenseNotFound
	}
	u.licenses[id].Status = lcp.StatusRevoked
	return nil
}

func (u *statefulLicenseUsecase) status(id string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.licenses[id].Status
}

func TestStatusDocumentAndDownloadReflectRevokedState(t *testing.T) {
	uc := newStatefulLicenseUsecase()
	uc.licenses["lic1"] = &lcp.License{ID: "lic1", Status: lcp.StatusReady, LCPL: `{"id":"lic1"}`}

	statusHandler := LicenseStatusDocument(uc)
	downloadHandler := NewLicenseDownloadHandler(uc, noopLCPLProvider{})

	// Before revocation: status document reports ready and download works.
	readyRec := httptest.NewRecorder()
	statusHandler(readyRec, httptest.NewRequest(http.MethodGet, "/licenses/lic1/status", nil))
	if readyRec.Code != http.StatusOK || !strings.Contains(readyRec.Body.String(), `"status":"ready"`) {
		t.Fatalf("expected ready status document, got %d: %s", readyRec.Code, readyRec.Body.String())
	}

	okRec := httptest.NewRecorder()
	downloadHandler.ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, "/licenses/lic1.lcpl", nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected download 200 before revocation, got %d: %s", okRec.Code, okRec.Body.String())
	}

	if err := uc.Revoke(context.Background(), "lic1"); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}

	// After revocation: status document reports revoked.
	revokedRec := httptest.NewRecorder()
	statusHandler(revokedRec, httptest.NewRequest(http.MethodGet, "/licenses/lic1/status", nil))
	if revokedRec.Code != http.StatusOK || !strings.Contains(revokedRec.Body.String(), `"status":"revoked"`) {
		t.Fatalf("expected revoked status document, got %d: %s", revokedRec.Code, revokedRec.Body.String())
	}

	// And the download entry returns 410 Gone.
	goneRec := httptest.NewRecorder()
	downloadHandler.ServeHTTP(goneRec, httptest.NewRequest(http.MethodGet, "/licenses/lic1.lcpl", nil))
	if goneRec.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone for revoked license download, got %d: %s", goneRec.Code, goneRec.Body.String())
	}

	// Both entry points read the same persisted state; admin list agrees too.
	adminRec := httptest.NewRecorder()
	NewAdminLicensesHandler(uc).ServeHTTP(adminRec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/licenses", nil))
	if adminRec.Code != http.StatusOK || !strings.Contains(adminRec.Body.String(), `"status":"revoked"`) {
		t.Fatalf("admin list must show revoked, got %d: %s", adminRec.Code, adminRec.Body.String())
	}
}

func TestConcurrentRevokeAndUpdateHTTPConvergesToRevoked(t *testing.T) {
	uc := newStatefulLicenseUsecase()
	uc.licenses["lic1"] = &lcp.License{ID: "lic1", Status: lcp.StatusReady, LCPL: `{"id":"lic1"}`}
	handler := NewAdminLicensesHandler(uc)

	end := "2026-12-31T00:00:00Z"
	const goroutines = 32
	var wg sync.WaitGroup
	var codesMu sync.Mutex
	var updateCodes []int
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		if i%2 == 0 {
			go func() {
				defer wg.Done()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/licenses/lic1/revoke", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("revoke returned %d", rec.Code)
				}
			}()
		} else {
			go func() {
				defer wg.Done()
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/admin/licenses/lic1", strings.NewReader(`{"endDate":"`+end+`"}`)))
				codesMu.Lock()
				updateCodes = append(updateCodes, rec.Code)
				codesMu.Unlock()
			}()
		}
	}
	wg.Wait()

	if got := uc.status("lic1"); got != lcp.StatusRevoked {
		t.Fatalf("persisted state must converge to revoked, got %q", got)
	}
	for _, code := range updateCodes {
		if code != http.StatusOK && code != http.StatusBadRequest {
			t.Fatalf("update must return 200 (pre-revoke race) or 400 (post-revoke), got %d", code)
		}
	}
	// No update response may remain "successful" against a revoked license:
	// the final stored state is revoked regardless of ordering.
	lic, _ := uc.GetByID(context.Background(), "lic1")
	if lic.Status != lcp.StatusRevoked {
		t.Fatal("update overwrote the revoked state")
	}
}
