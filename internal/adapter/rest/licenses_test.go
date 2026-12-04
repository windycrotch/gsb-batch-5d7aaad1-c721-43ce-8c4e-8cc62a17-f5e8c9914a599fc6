package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
)

type fakeAdminLicenseUsecase struct {
	mu       sync.Mutex
	licenses []*lcp.License
	updated  *time.Time
	revoked  string
	// updateErr/revokeErr let a test force the use case's error contract.
	updateErr error
	revokeErr error
}

func (f *fakeAdminLicenseUsecase) Create(context.Context, *lcp.LicenseInput) (*lcp.License, error) {
	return nil, nil
}

func (f *fakeAdminLicenseUsecase) GetByID(_ context.Context, id string) (*lcp.License, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, lic := range f.licenses {
		if lic.ID == id {
			copy := *lic
			return &copy, nil
		}
	}
	return nil, nil
}

func (f *fakeAdminLicenseUsecase) GetByPublication(context.Context, *string) ([]*lcp.License, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*lcp.License, len(f.licenses))
	copy(out, f.licenses)
	return out, nil
}

func (f *fakeAdminLicenseUsecase) UpdateEndDate(_ context.Context, id string, endDate *time.Time) (*lcp.License, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	for _, lic := range f.licenses {
		if lic.ID == id {
			lic.EndDate = endDate
			copy := *lic
			f.updated = endDate
			return &copy, nil
		}
	}
	return nil, lcp.ErrLicenseNotFound
}

func (f *fakeAdminLicenseUsecase) Revoke(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revokeErr != nil {
		return f.revokeErr
	}
	for _, lic := range f.licenses {
		if lic.ID == id {
			lic.Status = lcp.StatusRevoked
			f.revoked = id
			return nil
		}
	}
	return lcp.ErrLicenseNotFound
}

func TestAdminLicensesList(t *testing.T) {
	handler := NewAdminLicensesHandler(&fakeAdminLicenseUsecase{
		licenses: []*lcp.License{{ID: "lic1", Status: lcp.StatusReady}},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/licenses", nil)

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"lic1"`) {
		t.Fatalf("unexpected response %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminLicensesListShowsRevokedAndNeverReady(t *testing.T) {
	handler := NewAdminLicensesHandler(&fakeAdminLicenseUsecase{
		licenses: []*lcp.License{{ID: "lic1", Status: lcp.StatusRevoked}},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/licenses", nil)

	handler.ServeHTTP(rec, req)

	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"status":"revoked"`) {
		t.Fatalf("expected revoked in admin list, got %d: %s", rec.Code, body)
	}
	if strings.Contains(body, `"status":"ready"`) {
		t.Fatalf("revoked license must not be reported as ready: %s", body)
	}
}

func TestAdminLicensesUpdateAndRevoke(t *testing.T) {
	usecase := &fakeAdminLicenseUsecase{licenses: []*lcp.License{{ID: "lic1", Status: lcp.StatusReady}}}
	handler := NewAdminLicensesHandler(usecase)

	patchRec := httptest.NewRecorder()
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/licenses/lic1", strings.NewReader(`{"endDate":"2026-05-31T00:00:00Z"}`))
	handler.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK || usecase.updated == nil {
		t.Fatalf("unexpected patch response %d: %s", patchRec.Code, patchRec.Body.String())
	}

	revokeRec := httptest.NewRecorder()
	revokeReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/licenses/lic1/revoke", nil)
	handler.ServeHTTP(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK || usecase.revoked != "lic1" {
		t.Fatalf("unexpected revoke response %d: %s", revokeRec.Code, revokeRec.Body.String())
	}
}

func TestAdminLicensesUpdateRevokedReturns400(t *testing.T) {
	usecase := &fakeAdminLicenseUsecase{
		licenses:  []*lcp.License{{ID: "lic1", Status: lcp.StatusRevoked}},
		updateErr: lcp.ErrLicenseRevoked,
	}
	handler := NewAdminLicensesHandler(usecase)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/licenses/lic1", strings.NewReader(`{"endDate":"2026-12-31T00:00:00Z"}`))
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for end date update on revoked license, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminLicensesUpdateMissingReturns404(t *testing.T) {
	handler := NewAdminLicensesHandler(&fakeAdminLicenseUsecase{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/admin/licenses/missing", strings.NewReader(`{"endDate":"2026-12-31T00:00:00Z"}`))
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing license, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminLicensesRevokeMissingReturns404(t *testing.T) {
	handler := NewAdminLicensesHandler(&fakeAdminLicenseUsecase{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/licenses/missing/revoke", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing license revoke, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminLicensesRevokeErrorReturns400(t *testing.T) {
	usecase := &fakeAdminLicenseUsecase{revokeErr: errors.New("status server unavailable")}
	handler := NewAdminLicensesHandler(usecase)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/licenses/lic1/revoke", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when revocation fails, got %d: %s", rec.Code, rec.Body.String())
	}
}
