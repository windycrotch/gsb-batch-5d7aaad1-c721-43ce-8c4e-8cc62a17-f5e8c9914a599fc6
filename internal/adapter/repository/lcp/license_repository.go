package lcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/amirhdev/ebook-lcp-server/internal/domain/lcp"
)

type LicenseRepository interface {
	Save(ctx context.Context, license *lcp.License) error
	FindByID(ctx context.Context, id string) (*lcp.License, error)
	FindByPublication(ctx context.Context, publicationID *string) ([]*lcp.License, error)
	Delete(ctx context.Context, id string) error
	Revoke(ctx context.Context, id string) (*lcp.License, error)
	UpdateEndDate(ctx context.Context, id string, endDate *time.Time) (*lcp.License, error)
}

type licenseRepository struct {
	mu       sync.RWMutex
	licenses []*lcp.License
	path     string
}

func NewLicenseRepository() LicenseRepository {
	return &licenseRepository{}
}

func NewPersistentLicenseRepository(path string) (LicenseRepository, error) {
	repo := &licenseRepository{path: path}
	if err := repo.load(); err != nil {
		return nil, err
	}
	return repo, nil
}

func (r *licenseRepository) Save(ctx context.Context, license *lcp.License) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if license.Status == "" {
		license.Status = lcp.StatusReady
	}
	stored := cloneLicense(license)
	for _, existing := range r.licenses {
		if existing.ID == stored.ID {
			// The revoked state is terminal: a plain Save must never move a
			// revoked license back to ready or otherwise overwrite it.
			if existing.Status == lcp.StatusRevoked && stored.Status != lcp.StatusRevoked {
				return lcp.ErrLicenseRevoked
			}
			*existing = *stored
			return r.persistLocked()
		}
	}
	r.licenses = append(r.licenses, stored)
	return r.persistLocked()
}

func (r *licenseRepository) FindByID(ctx context.Context, id string) (*lcp.License, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, lic := range r.licenses {
		if lic.ID == id {
			found := cloneLicense(lic)
			if found.Status == "" {
				found.Status = lcp.StatusReady
			}
			return found, nil
		}
	}
	return nil, nil
}

func (r *licenseRepository) FindByPublication(ctx context.Context, publicationID *string) ([]*lcp.License, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var result []*lcp.License
	for _, lic := range r.licenses {
		if publicationID == nil || lic.PublicationID == *publicationID {
			item := cloneLicense(lic)
			if item.Status == "" {
				item.Status = lcp.StatusReady
			}
			result = append(result, item)
		}
	}
	return result, nil
}

func (r *licenseRepository) Delete(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	filtered := r.licenses[:0]
	for _, lic := range r.licenses {
		if lic.ID != id {
			filtered = append(filtered, lic)
		}
	}
	r.licenses = filtered
	return r.persistLocked()
}

// Revoke performs the ready -> revoked transition atomically under the write
// lock. An already revoked license is reported via ErrLicenseRevoked so the
// use case keeps the operation idempotent without re-emitting side effects.
func (r *licenseRepository) Revoke(_ context.Context, id string) (*lcp.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, lic := range r.licenses {
		if lic.ID != id {
			continue
		}
		if lic.Status == lcp.StatusRevoked {
			return cloneLicense(lic), lcp.ErrLicenseRevoked
		}
		lic.Status = lcp.StatusRevoked
		if err := r.persistLocked(); err != nil {
			return nil, err
		}
		return cloneLicense(lic), nil
	}
	return nil, lcp.ErrLicenseNotFound
}

// UpdateEndDate adjusts the end date only while the license is still ready.
// The whole check-and-write runs under the write lock, so a concurrent revoke
// can never be overwritten by a successful end date update.
func (r *licenseRepository) UpdateEndDate(_ context.Context, id string, endDate *time.Time) (*lcp.License, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, lic := range r.licenses {
		if lic.ID != id {
			continue
		}
		if lic.Status != lcp.StatusReady {
			// Revoked is terminal; any other non-ready state is likewise not
			// eligible for a loan extension.
			return cloneLicense(lic), lcp.ErrLicenseRevoked
		}
		lic.EndDate = endDate
		if err := r.persistLocked(); err != nil {
			return nil, err
		}
		return cloneLicense(lic), nil
	}
	return nil, lcp.ErrLicenseNotFound
}

func (r *licenseRepository) load() error {
	if r.path == "" {
		return nil
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return json.Unmarshal(data, &r.licenses)
}

func (r *licenseRepository) persistLocked() error {
	if r.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r.licenses, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(r.path, data, 0o600)
}

// cloneLicense returns a detached copy so callers cannot mutate repository
// state outside of its lock. Pointer fields and the time values are copied.
func cloneLicense(lic *lcp.License) *lcp.License {
	if lic == nil {
		return nil
	}
	copy := *lic
	if lic.RightPrint != nil {
		v := *lic.RightPrint
		copy.RightPrint = &v
	}
	if lic.RightCopy != nil {
		v := *lic.RightCopy
		copy.RightCopy = &v
	}
	if lic.StartDate != nil {
		v := *lic.StartDate
		copy.StartDate = &v
	}
	if lic.EndDate != nil {
		v := *lic.EndDate
		copy.EndDate = &v
	}
	return &copy
}
