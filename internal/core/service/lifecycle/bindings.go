package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Bindings maintains the tenant's workflow bindings to stage types (§7.1.26).
type Bindings struct {
	tx       port.Transactor
	store    portlc.BindingStore
	catalog  portlc.WorkflowCatalog
	evidence port.EvidenceLog
	now      func() time.Time
	newID    func() uuid.UUID
}

func NewBindings(tx port.Transactor, store portlc.BindingStore, catalog portlc.WorkflowCatalog, log port.EvidenceLog) *Bindings {
	return &Bindings{tx: tx, store: store, catalog: catalog, evidence: log, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (b *Bindings) List(ctx context.Context, id identity.Identity) ([]lifecycle.Binding, error) {
	if !id.HasRole(identity.RoleTenderAdmin) && !id.IsTenantAdmin() {
		return nil, errcode.New(errcode.RoleInsufficient, "")
	}
	return b.store.Bindings(ctx, id.TenantID)
}

func (b *Bindings) Put(ctx context.Context, id identity.Identity, in lifecycle.Binding) (lifecycle.Binding, error) {
	if !id.IsTenantAdmin() {
		return lifecycle.Binding{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if !lifecycle.ValidStageType(in.StageType) {
		return lifecycle.Binding{}, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "stage_type", Message: "is not a stage type"})
	}
	if in.PerPackage && !lifecycle.PackageCapable(in.StageType) {
		return lifecycle.Binding{}, errcode.New(errcode.WorkflowBindingInvalid, "only subcontractor procurement and vendor bid evaluation run per package")
	}
	wf, err := b.catalog.Workflow(ctx, id, in.WorkflowID)
	if err != nil {
		return lifecycle.Binding{}, err
	}
	if wf.PublishedVersion == nil {
		return lifecycle.Binding{}, errcode.New(errcode.WorkflowNotPublished, "")
	}
	var out lifecycle.Binding
	err = b.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		out, err = b.store.UpsertBinding(ctx, b.newID(), id.TenantID, in)
		switch {
		case errors.Is(err, lifecycle.ErrPackageWorkflowBound):
			return errcode.New(errcode.PackageWorkflowAlreadyBound, "")
		case errors.Is(err, lifecycle.ErrStageBindingExists):
			return errcode.New(errcode.StageBindingExists, "")
		case err != nil:
			return err
		}
		return b.append(ctx, id, map[string]any{
			"workflow_id": in.WorkflowID, "stage_type": in.StageType, "per_package": in.PerPackage, "removed": false,
		})
	})
	return out, err
}

func (b *Bindings) Delete(ctx context.Context, id identity.Identity, workflowID uuid.UUID) error {
	if !id.IsTenantAdmin() {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return b.tx.RunInTx(ctx, func(ctx context.Context) error {
		cur, err := b.store.Binding(ctx, id.TenantID, workflowID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		deleted, err := b.store.DeleteBinding(ctx, id.TenantID, workflowID)
		if err != nil {
			return err
		}
		if !deleted {
			return nil
		}
		return b.append(ctx, id, map[string]any{
			"workflow_id": workflowID, "stage_type": cur.StageType, "per_package": cur.PerPackage, "removed": true,
		})
	})
}

func (b *Bindings) append(ctx context.Context, id identity.Identity, facts map[string]any) error {
	_, err := b.evidence.Append(ctx, evidence.Draft{
		ID: b.newID(), TenantID: id.TenantID, ChainKey: id.TenantID, OccurredAt: b.now(), EntryType: lifecycle.EntryBindingChanged,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return err
}
