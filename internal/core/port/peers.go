package port

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
)

type GrantPair struct {
	TenderID uuid.UUID
	UserID   uuid.UUID
}

type Grants interface {
	Check(ctx context.Context, tenantID, tenderID, userID uuid.UUID, strong bool) (access.Grant, error)
	BatchCheck(ctx context.Context, tenantID uuid.UUID, pairs []GrantPair) ([]access.Grant, error)
}

type SystemDepartments interface {
	Resolve(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error)
}

// TenantRole is one role of the Catalog roles read. A retired role is in the read with Active false.
type TenantRole struct {
	ID         uuid.UUID `json:"id"`
	Active     bool      `json:"active"`
	Assignable bool      `json:"assignable"`
}

// TenantRoles is the Catalog roles read (§16.7): the tenant's roles by code, retired ones included. An outage answers
// DEPARTMENTS_UNAVAILABLE.
type TenantRoles interface {
	Roles(ctx context.Context, tenantID uuid.UUID) (map[string]TenantRole, error)
}

// RoleHolders is Org & Membership's members-by-role read (§16.4): the active members of the tenant who hold the role.
type RoleHolders interface {
	Holders(ctx context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error)
}

// DepartmentDirectory is the tenant's department list from Org & Membership (§16.4).
type DepartmentDirectory interface {
	Active(ctx context.Context, tenantID uuid.UUID) (map[uuid.UUID]string, error)
	Names(ctx context.Context, tenantID uuid.UUID) map[uuid.UUID]string
}

// Memberships answers whether a person is an active member of one of the departments, from Org & Membership (§16.4).
type Memberships interface {
	InAny(ctx context.Context, tenantID, userID uuid.UUID, departments []uuid.UUID) (bool, error)
}

// Entitlements is a tenant's answer from the Entitlements service (§16.9).
type Entitlements struct {
	Version               string
	Plan                  string
	State                 string
	FeatureFlags          []string
	ConcurrentTenderLimit *int
}

// Active is false for a tenant whose state stops new work.
func (e Entitlements) Active() bool { return e.State != "read_only" && e.State != "suspended" }

// EntitlementSource serves the cached answer of §11.5; a failed read past the bound answers ENTITLEMENTS_UNAVAILABLE.
type EntitlementSource interface {
	Get(ctx context.Context, tenantID uuid.UUID) (Entitlements, error)
	Invalidate(ctx context.Context, tenantID uuid.UUID)
}
