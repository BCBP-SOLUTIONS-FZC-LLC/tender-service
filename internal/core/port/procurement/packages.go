// Package procurement holds the ports of the Procurement module (LLD §7.5).
package procurement

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// PackageFilter selects a page of a Tender's Packages in package-list order.
type PackageFilter struct {
	State *procurement.PackageState
	// AfterOrdinal is the ordinal of the last Package of the previous page.
	AfterOrdinal *int
	Limit        int
}

// PackageListDeliverable is an approved Deliverable of a Stage-level subcontractor_procurement Stage, with the profile
// version it pinned, which names the package list's key.
type PackageListDeliverable struct {
	Key            string
	ProfileVersion string
}

type PackageStore interface {
	List(ctx context.Context, tenantID, tenderID uuid.UUID, f PackageFilter) ([]procurement.Package, error)
	// Get reads a Package of the Tender with its counts; another Tender's Package answers ErrNotFound.
	Get(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error)
	GetForUpdate(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error)
	// Insert takes the next free ordinal. It answers ErrOrdinalTaken when a concurrent creation took it, and
	// ErrPackageLimit past ordinal 250.
	Insert(ctx context.Context, id, tenantID, tenderID uuid.UUID, in procurement.NewPackage) (procurement.Package, error)
	// Update replaces the named fields of a Package at the version that is not selected or abandoned; no match
	// answers ErrNotFound.
	Update(ctx context.Context, tenantID, packageID uuid.UUID, version int64, p procurement.Patch) error
	SectionOfTender(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (bool, error)
	ApprovedPackageListCandidates(ctx context.Context, tenantID, tenderID uuid.UUID) ([]PackageListDeliverable, error)
}

// VendorIssues reads every issue sent to a Package's vendors, from its vendor_package Submission records.
type VendorIssues interface {
	VendorIssues(ctx context.Context, tenantID, packageID uuid.UUID) ([]procurement.Issue, error)
}
