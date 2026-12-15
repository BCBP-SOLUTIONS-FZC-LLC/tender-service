package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.KeyReader = (*Keys)(nil)

var _ portdoc.PostAwardReader = (*Keys)(nil)

// PostAwardRequirements answers the post-award securities the Key Tender Information requires (LLD §7.6.6 step 1).
// A version holds its fields under the keys of the tenant's extraction schema, and neither the LLD nor the Domain
// Profile names the fields that carry the performance bond, the advance payment guarantee or the insurances, their
// amounts or their due days. Until it does, no requirement is read and a letter of award only marks the bid bonds.
func (k *Keys) PostAwardRequirements(context.Context, uuid.UUID, uuid.UUID) ([]documents.PostAwardRequirement, error) {
	return nil, nil
}

// LatestKeyInformation reads and decrypts the latest version, for another module's computation. It checks no caller:
// the caller has checked standing on the Tender. The read binds the tenant, for a job or an inbound step.
func (k *Keys) LatestKeyInformation(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error) {
	v, err := k.LatestKeyVersion(ctx, tenantID, tenderID)
	if err != nil {
		return documents.KeyVersion{}, documents.KeyInformation{}, err
	}
	info, err := k.open(ctx, v)
	return v, info, err
}

// LatestKeyVersion reads the latest version without opening it, for the pricing hand-off, which records the version it
// sent (LLD §7.6.7 step 2). A Tender with no version answers documents.ErrNotFound.
func (k *Keys) LatestKeyVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, error) {
	var v documents.KeyVersion
	err := k.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		v, err = k.store.LatestKey(ctx, tenantID, tenderID)
		return err
	})
	return v, err
}
