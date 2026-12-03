package port

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

// ProfileSource reads the Domain Profile of the tender domain (LLD §11.3, §16.12).
type ProfileSource interface {
	Latest(ctx context.Context, tenantID uuid.UUID) (profile.Profile, error)
	Pinned(ctx context.Context, tenantID uuid.UUID, version string) (profile.Profile, error)
	// Invalidate drops the cached latest profile of a tenant for DomainProfilePublished. A nil
	// tenant means every tenant; port.Cache has no key scan, so that case does nothing and the
	// latest keys expire by their soft time to live.
	Invalidate(ctx context.Context, tenantID *uuid.UUID)
}
