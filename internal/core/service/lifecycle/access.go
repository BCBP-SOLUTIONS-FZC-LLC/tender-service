// Package lifecycle holds the use cases of the lifecycle module (LLD §7.1).
package lifecycle

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

type Access struct {
	depts  port.SystemDepartments
	grants port.Grants
	store  portlc.Store
	steps  portlc.WorkflowEngine
	now    func() time.Time
}

// WithSteps makes the holder of an open step of a Tender's workflow a member
// with standing (§7.1.0 standing item 3).
func (a *Access) WithSteps(engine portlc.WorkflowEngine) *Access {
	a.steps = engine
	return a
}

func NewAccess(depts port.SystemDepartments, grants port.Grants, store portlc.Store) *Access {
	return &Access{depts: depts, grants: grants, store: store, now: time.Now}
}

func (a *Access) RequireTenderAdmin(id identity.Identity) error {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// RequireAdmin admits a Tender Admin or a Tenant Admin (§5.2.1.6.7).
func (a *Access) RequireAdmin(id identity.Identity) error {
	if !id.HasRole(identity.RoleTenderAdmin) && !id.IsTenantAdmin() {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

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

// TenderBDDepartment is the tenant's Tender/BD system department, resolved from its code (§7.1.0); uuid.Nil when
// the tenant has none.
func (a *Access) TenderBDDepartment(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, error) {
	sys, err := a.depts.Resolve(ctx, tenantID)
	return sys.TenderBD, err
}

// ContractsLevel is the caller's level in the Contracts department, resolved from the system department code
// (§7.1.0); LevelNone when the caller holds none or the tenant has no such department.
func (a *Access) ContractsLevel(ctx context.Context, id identity.Identity) (identity.Level, error) {
	sys, err := a.depts.Resolve(ctx, id.TenantID)
	if err != nil {
		return identity.LevelNone, err
	}
	if sys.Contracts == uuid.Nil {
		return identity.LevelNone, nil
	}
	return id.LevelIn(sys.Contracts), nil
}

// RequireContractsApprover admits a caller at approver level in the Contracts department (§7.6.14 step 2).
func (a *Access) RequireContractsApprover(ctx context.Context, id identity.Identity) error {
	level, err := a.ContractsLevel(ctx, id)
	if err != nil {
		return err
	}
	if level != identity.LevelApprover {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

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

// Prepare resolves the caller's broad standing before a Tender is read, so an
// outage of the department catalogue answers the same for every Tender id.
func (a *Access) Prepare(ctx context.Context, id identity.Identity) error {
	_, err := a.broad(ctx, id)
	return err
}

func (a *Access) Standing(ctx context.Context, id identity.Identity, t lifecycle.Tender, need access.Level, strong bool) error {
	if t.Restricted {
		return a.grant(ctx, id, t.ID, need, strong)
	}
	broad, err := a.broad(ctx, id)
	if err != nil || broad {
		return err
	}
	// A shared department may read and act on nothing (§12.5).
	if need == access.LevelView && overlaps(id, t.SharedDepartmentIDs) {
		return nil
	}
	working, err := a.store.WorkingDepartments(ctx, id.TenantID, t.ID)
	if err != nil {
		return err
	}
	if overlaps(id, working) {
		return nil
	}
	// A failed step read fails closed, with the answer a missing Tender gets.
	if held, err := a.holdsStepOf(ctx, id, []uuid.UUID{t.ID}); err == nil && held[t.ID] {
		return nil
	}
	return notFound()
}

// holdsStepOf reports, of the given Tenders, those on which the caller holds
// an open step.
func (a *Access) holdsStepOf(ctx context.Context, id identity.Identity, tenderIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if a.steps == nil || len(tenderIDs) == 0 {
		return out, nil
	}
	steps, err := a.steps.OpenSteps(ctx, id, nil, &id.UserID)
	if err != nil {
		return nil, err
	}
	return a.stepTenders(ctx, id.TenantID, steps, tenderIDs)
}

func (a *Access) stepTenders(ctx context.Context, tenantID uuid.UUID, steps []portlc.Step, tenderIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	instances := make([]uuid.UUID, 0, len(steps))
	for _, s := range steps {
		instances = append(instances, s.InstanceID)
	}
	stages, err := a.store.StagesOfInstances(ctx, tenantID, instances)
	if err != nil {
		return nil, err
	}
	for _, st := range stages {
		if slices.Contains(tenderIDs, st.TenderID) {
			out[st.TenderID] = true
		}
	}
	return out, nil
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

// grantsOf reports which users hold a live grant at view level on one Tender.
func (a *Access) grantsOf(ctx context.Context, tenantID, tenderID uuid.UUID, users []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	now := a.now()
	for start := 0; start < len(users); start += 50 {
		chunk := users[start:min(start+50, len(users))]
		pairs := make([]port.GrantPair, len(chunk))
		for i, u := range chunk {
			pairs[i] = port.GrantPair{TenderID: tenderID, UserID: u}
		}
		grants, err := a.grants.BatchCheck(ctx, tenantID, pairs)
		if err != nil {
			return nil, err
		}
		for i, g := range grants {
			out[chunk[i]] = g.Allows(access.LevelView, now)
		}
	}
	return out, nil
}

// maxGrantPairs is the most pairs one grant check takes.
const maxGrantPairs = 50

func (a *Access) VisibleRestricted(ctx context.Context, id identity.Identity, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	now := a.now()
	for chunk := range slices.Chunk(ids, maxGrantPairs) {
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

// requireAdmin admits a Tender Admin or a Tenant Admin. Restriction, grants and
// shares need no grant, so the administrators are never locked out (§7.1.27).
func requireAdmin(id identity.Identity) error {
	if !id.HasRole(identity.RoleTenderAdmin) && !id.IsTenantAdmin() {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// securityEpochTTL outlives a dashboard item's 60 second freshness (§11.2).
const securityEpochTTL = 180 * time.Second

// setSecurityEpoch makes dashboard items built before a change of who may see
// the Tender stale (§11.2).
func setSecurityEpoch(ctx context.Context, cache port.Cache, now time.Time, tenantID, tenderID uuid.UUID) {
	cache.Set(ctx, epochKey(tenantID, tenderID), []byte(strconv.FormatInt(now.UnixMilli(), 10)), securityEpochTTL)
}

func epochKey(tenantID, tenderID uuid.UUID) string {
	return "tnd:dashx:" + tenantID.String() + ":" + tenderID.String()
}

// lockTender takes the Tender row lock that orders every transaction writing
// the Tender's evidence or its ordered events (§10.2 rule 1).
func lockTender(ctx context.Context, store portlc.Store, tenantID, tenderID uuid.UUID) error {
	_, err := store.GetForUpdate(ctx, tenantID, tenderID)
	return err
}

func DashboardKey(tenantID, userID uuid.UUID) string {
	return "tnd:dash:" + tenantID.String() + ":" + userID.String()
}
