package lifecycle

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func (s *Store) Bindings(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.Binding, error) {
	var rows []sqlcgen.StageWorkflowBinding
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListBindings(ctx, tenantID)
		return e
	})
	out := make([]lifecycle.Binding, len(rows))
	for i, r := range rows {
		out[i] = binding(r)
	}
	return out, err
}

func (s *Store) Binding(ctx context.Context, tenantID, workflowID uuid.UUID) (lifecycle.Binding, error) {
	var row sqlcgen.StageWorkflowBinding
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetBinding(ctx, sqlcgen.GetBindingParams{TenantID: tenantID, WorkflowID: workflowID})
		return e
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return lifecycle.Binding{}, lifecycle.ErrNotFound
	}
	return binding(row), err
}

func (s *Store) UpsertBinding(ctx context.Context, id, tenantID uuid.UUID, b lifecycle.Binding) (lifecycle.Binding, error) {
	var row sqlcgen.StageWorkflowBinding
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpsertBinding(ctx, sqlcgen.UpsertBindingParams{
			ID: id, TenantID: tenantID, WorkflowID: b.WorkflowID, StageType: sqlcgen.StageType(b.StageType), PerPackage: b.PerPackage,
		})
		return e
	})
	switch pgcommon.ConstraintName(err) {
	case "stage_binding_per_package_uq":
		return lifecycle.Binding{}, lifecycle.ErrPackageWorkflowBound
	case "stage_binding_stage_level_uq":
		return lifecycle.Binding{}, lifecycle.ErrStageBindingExists
	}
	return binding(row), err
}

func (s *Store) DeleteBinding(ctx context.Context, tenantID, workflowID uuid.UUID) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.DeleteBinding(ctx, sqlcgen.DeleteBindingParams{TenantID: tenantID, WorkflowID: workflowID})
		return e
	})
	return n > 0, err
}

func binding(r sqlcgen.StageWorkflowBinding) lifecycle.Binding {
	return lifecycle.Binding{
		WorkflowID: r.WorkflowID, StageType: string(r.StageType), PerPackage: r.PerPackage,
		RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}
