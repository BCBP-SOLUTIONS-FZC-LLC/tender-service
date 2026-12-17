package authoring

import (
	"context"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

var _ portauth.ExportStore = (*Store)(nil)

func (s *Store) ExportDeliverables(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]portauth.ExportDeliverable, error) {
	var rows []sqlcgen.ExportDeliverablesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportDeliverables(ctx, sqlcgen.ExportDeliverablesParams{TenantID: tenantID, CursorID: pg.UUID(after), PageSize: int32(limit)})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]portauth.ExportDeliverable, len(rows))
	for i, r := range rows {
		out[i] = portauth.ExportDeliverable{
			ID: r.ID, TenderID: r.TenderID, StageID: r.StageID, PackageID: pg.FromUUID(r.PackageID), Key: r.DeliverableKey,
			OwningDepartmentID: r.OwningDepartmentID, ContributingDepartmentIDs: r.ContributingDepartmentIds, State: string(r.State),
			PrepareNodeKey: pg.FromText(r.PrepareNodeKey), ReviewNodeKey: pg.FromText(r.ReviewNodeKey), ApproveNodeKey: pg.FromText(r.ApproveNodeKey),
			OwnerUserID: pg.FromUUID(r.OwnerUserID), DueAt: pg.FromTimestamp(r.DueAt),
			RecordVersion: r.RecordVersion, OccurredAt: r.OccurredAt, ChainSeq: r.ChainSeq,
		}
	}
	return out, nil
}

func (s *Store) ExportSections(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]portauth.ExportSection, error) {
	var rows []sqlcgen.ExportSectionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportSections(ctx, sqlcgen.ExportSectionsParams{TenantID: tenantID, CursorID: pg.UUID(after), PageSize: int32(limit)})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]portauth.ExportSection, len(rows))
	for i, r := range rows {
		out[i] = portauth.ExportSection{
			ID: r.ID, TenderID: r.TenderID, DeliverableID: r.DeliverableID, State: string(r.State), OccurredAt: r.OccurredAt, ChainSeq: r.ChainSeq,
		}
	}
	return out, nil
}
