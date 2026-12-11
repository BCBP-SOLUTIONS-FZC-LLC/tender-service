package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Gate implements portlc.TenderAccess for the other modules.
type Gate struct{ t *Tenders }

var _ portlc.TenderAccess = Gate{}

func NewGate(t *Tenders) Gate { return Gate{t: t} }

// NewLockGate serves the jobs, which lock Tenders and read departments but load none with a caller.
func NewLockGate(store portlc.Store) Gate { return Gate{t: &Tenders{store: store}} }

// WithGrantList lets a job's gate read a restricted Tender's grant holders for its events (§6.2.3.1).
func (g Gate) WithGrantList(l portlc.SystemGrantList) Gate {
	return Gate{t: &Tenders{store: g.t.store, grantList: l, now: time.Now}}
}

func (g Gate) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	return g.t.load(ctx, id, tenderID, need, strong)
}

func (g Gate) Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	return g.t.readStage(ctx, tenantID, tenderID, stageID)
}

func (g Gate) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	return g.t.lock(ctx, tenantID, tenderID)
}

func (g Gate) WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	return g.t.store.WorkingDepartments(ctx, tenantID, tenderID)
}

func (g Gate) Holders(ctx context.Context, t lifecycle.Tender, actor uuid.UUID) []uuid.UUID {
	return g.t.Holders(ctx, t, actor)
}

func (g Gate) DepartmentsChanged(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) (map[string]any, error) {
	t, err := g.t.store.RaiseDepartmentsVersion(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	working, err := g.t.store.WorkingDepartments(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	return lifecycle.DepartmentsEvent(t, working, chainSeq), nil
}

func (g Gate) RequireTenderBDOrAdmin(ctx context.Context, id identity.Identity) error {
	return g.t.access.RequireTenderBDOrAdmin(ctx, id)
}

func (g Gate) ContractsLevel(ctx context.Context, id identity.Identity) (identity.Level, error) {
	return g.t.access.ContractsLevel(ctx, id)
}

func (g Gate) RequireContractsApprover(ctx context.Context, id identity.Identity) error {
	return g.t.access.RequireContractsApprover(ctx, id)
}

func (g Gate) VisibleRestricted(ctx context.Context, id identity.Identity, tenderIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	return g.t.access.VisibleRestricted(ctx, id, tenderIDs)
}

func (g Gate) SetCollection(ctx context.Context, tenantID, tenderID, collectionID uuid.UUID) error {
	return g.t.store.SetCollection(ctx, tenantID, tenderID, collectionID)
}
