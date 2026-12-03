// Package lifecycle holds the use cases of the lifecycle module (LLD §7.1).
package lifecycle

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Access answers the role, standing and grant questions of §7.1.0 and §12.4.
type Access struct {
	depts  port.SystemDepartments
	grants port.Grants
	store  portlc.Store
	now    func() time.Time
}

// NewAccess returns the access checks.
func NewAccess(depts port.SystemDepartments, grants port.Grants, store portlc.Store) *Access {
	return &Access{depts: depts, grants: grants, store: store, now: time.Now}
}

// RequireTenderAdmin refuses a caller without tender_admin (§12.4 step 3).
func (a *Access) RequireTenderAdmin(id identity.Identity) error {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// RequireTenderBDOrAdmin refuses a caller who is neither a Tender/BD user nor
// a Tender Admin (§5.2.1.1.2).
func (a *Access) RequireTenderBDOrAdmin(ctx context.Context, id identity.Identity) error {
	if id.HasRole(identity.RoleTenderAdmin) {
		return nil
	}
	sys, err := a.depts.Resolve(ctx, id.TenantID)
	if err != nil {
		return err
	}
	if !sys.IsTenderBD(id) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// broad reports standing that needs no Tender row: Tender Admin, Tenant Admin
// or Tender/BD user (§7.1.0 Standing item 1).
func (a *Access) broad(ctx context.Context, id identity.Identity) (bool, error) {
	if id.HasRole(identity.RoleTenderAdmin) || id.IsTenantAdmin() {
		return true, nil
	}
	sys, err := a.depts.Resolve(ctx, id.TenantID)
	if err != nil {
		return false, err
	}
	return sys.IsTenderBD(id), nil
}

// Standing checks the caller's standing on t and, on a restricted Tender, a
// grant at need (§12.4 steps 4 and 5). Strong asks for the uncached grant read
// of a write (§12.7). A caller without standing gets 404 TENDER_NOT_FOUND, the
// same answer as a missing Tender.
func (a *Access) Standing(ctx context.Context, id identity.Identity, t lifecycle.Tender, need access.Level, strong bool) error {
	if t.Restricted {
		return a.grant(ctx, id, t.ID, need, strong)
	}
	broad, err := a.broad(ctx, id)
	if err != nil || broad {
		return err
	}
	if overlaps(id, t.SharedDepartmentIDs) {
		return nil
	}
	working, err := a.store.WorkingDepartments(ctx, id.TenantID, t.ID)
	if err != nil {
		return err
	}
	if overlaps(id, working) {
		return nil
	}
	// Step holding on a workflow of the Tender gives standing too (§7.1.0 item 3).
	// It is read from the Workflow Engine, built with the Stage slice.
	return notFound()
}

func (a *Access) grant(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) error {
	g, err := a.grants.Check(ctx, id.TenantID, tenderID, id.UserID, strong)
	if err != nil {
		return err
	}
	now := a.now()
	switch {
	case !g.Allows(access.LevelView, now):
		return notFound()
	case !g.Allows(need, now):
		return errcode.New(errcode.GrantLevelInsufficient, "")
	}
	return nil
}

// VisibleRestricted keeps the restricted Tenders the caller holds a grant on
// at view level, checked in batches of 50 (§5.2.1.1.1).
func (a *Access) VisibleRestricted(ctx context.Context, id identity.Identity, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	now := a.now()
	for start := 0; start < len(ids); start += 50 {
		chunk := ids[start:min(start+50, len(ids))]
		pairs := make([]port.GrantPair, len(chunk))
		for i, tid := range chunk {
			pairs[i] = port.GrantPair{TenderID: tid, UserID: id.UserID}
		}
		grants, err := a.grants.BatchCheck(ctx, id.TenantID, pairs)
		if err != nil {
			return nil, err
		}
		for i, g := range grants {
			if g.Allows(access.LevelView, now) {
				out[chunk[i]] = true
			}
		}
	}
	return out, nil
}

func overlaps(id identity.Identity, departments []uuid.UUID) bool {
	return slices.ContainsFunc(departments, func(d uuid.UUID) bool { return id.LevelIn(d) != identity.LevelNone })
}

func notFound() error {
	return errcode.New(errcode.TenderNotFound, "")
}
