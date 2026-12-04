package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.KeyReader = (*Keys)(nil)

// LatestKeyInformation reads and decrypts the latest version, for another module's computation. It checks no caller:
// the caller has checked standing on the Tender. The read binds the tenant, for a job or an inbound step.
func (k *Keys) LatestKeyInformation(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error) {
	var v documents.KeyVersion
	err := k.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		v, err = k.store.LatestKey(ctx, tenantID, tenderID)
		return err
	})
	if err != nil {
		return documents.KeyVersion{}, documents.KeyInformation{}, err
	}
	info, err := k.open(ctx, v)
	return v, info, err
}
