package lcp

import (
	"context"
	"errors"
	"time"
)

// Sentinel errors returned by the license lifecycle operations.
var (
	// ErrLicenseNotFound is returned when no license matches the given id.
	ErrLicenseNotFound = errors.New("license not found")
	// ErrLicenseRevoked is returned when a mutation is attempted against a
	// license that is already in the terminal revoked state.
	ErrLicenseRevoked = errors.New("license is revoked")
)

// PublicationRepository describes the persistence operations for publications.
type PublicationRepository interface {
	Save(ctx context.Context, pub *Publication) error
	FindAll(ctx context.Context) ([]*Publication, error)
	FindByID(ctx context.Context, id string) (*Publication, error)
}

// LicenseRepository describes the persistence operations for licenses.
type LicenseRepository interface {
	Save(ctx context.Context, license *License) error
	FindByID(ctx context.Context, id string) (*License, error)
	FindByPublication(ctx context.Context, publicationID *string) ([]*License, error)
	Delete(ctx context.Context, id string) error

	// Revoke moves a license into the terminal revoked state. It returns
	// ErrLicenseNotFound when the license does not exist and ErrLicenseRevoked
	// when it was already revoked, so callers can keep revocation idempotent
	// while emitting side effects at most once.
	Revoke(ctx context.Context, id string) (*License, error)

	// UpdateEndDate changes the end date of a ready license. It returns
	// ErrLicenseRevoked when the license is in the terminal revoked state and
	// ErrLicenseNotFound when it does not exist.
	UpdateEndDate(ctx context.Context, id string, endDate *time.Time) (*License, error)
}
