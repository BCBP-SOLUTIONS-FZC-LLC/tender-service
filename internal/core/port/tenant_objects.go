package port

import (
	"context"

	"github.com/google/uuid"
)

// TenantObjects deletes every object version under a key prefix in the document bucket and in the artifact bucket, for the
// destruction of a tenant (LLD §19.6 destruction step 5). Deleting under an absent prefix counts as done.
type TenantObjects interface {
	DeleteDocumentPrefix(ctx context.Context, prefix string) error
	// DeleteSealedPrefix leaves a version whose object lock has not ended, and reports that it did.
	DeleteSealedPrefix(ctx context.Context, prefix string) (kept bool, err error)
}

// TenantCache deletes every cache key that carries a tenant id (LLD §19.6 destruction step 7). A tenant with no key counts as
// done.
type TenantCache interface {
	DeleteTenant(ctx context.Context, tenantID uuid.UUID) error
}
