package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.ExportStore = (*Store)(nil)

func (s *Store) SnapshotTime(ctx context.Context) (time.Time, error) {
	var at time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		at, e = q.SnapshotTime(ctx)
		return e
	})
	return at.UTC(), err
}

func (s *Store) ExportTenders(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]portlc.ExportTender, error) {
	var rows []sqlcgen.ExportTendersRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportTenders(ctx, sqlcgen.ExportTendersParams{TenantID: tenantID, CursorID: pg.UUID(after), PageSize: int32(limit)})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]portlc.ExportTender, len(rows))
	for i, r := range rows {
		out[i] = portlc.ExportTender{
			ID: r.ID, State: string(r.State), ClientID: pg.FromUUID(r.ClientID), Sector: pg.FromText(r.Sector), Region: pg.FromText(r.Region),
			Restricted: r.Restricted, EstimatedValue: pg.FromNumeric(r.EstimatedValue), EstimatedValueCurrency: pg.FromText(r.EstimatedValueCurrency),
			ReceivedAt: r.ReceivedAt, SubmissionDeadline: pg.FromTimestamp(r.SubmissionDeadline), StateChangedAt: r.StateChangedAt,
			TerminalAt: pg.FromTimestamp(r.TerminalAt), BDOwnerUserID: pg.FromUUID(r.BdOwnerUserID), SharedDepartmentIDs: r.SharedDepartmentIds,
			DepartmentsVersion: r.DepartmentsVersion, ChainSeq: r.ChainSeq,
		}
		if r.HeldFromState.Valid {
			held := string(r.HeldFromState.TenderState)
			out[i].HeldFromState = &held
		}
	}
	return out, nil
}
