package commercial

import (
	"context"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.ExportStore = (*Store)(nil)

func (s *Store) ExportRecords(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]portcomm.ExportRecord, error) {
	var rows []sqlcgen.ExportTenderRecordsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportTenderRecords(ctx, sqlcgen.ExportTenderRecordsParams{TenantID: tenantID, CursorID: pg.UUID(after), PageSize: int32(limit)})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]portcomm.ExportRecord, len(rows))
	for i, r := range rows {
		out[i] = portcomm.ExportRecord{
			Type: r.RecordType, ID: r.ID, TenderID: r.TenderID, DeliverableID: pg.FromUUID(r.DeliverableID), State: pg.FromText(r.State),
			OccurredAt: r.OccurredAt, ChainSeq: r.ChainSeq,
		}
		if r.Kind != "" {
			out[i].Kind = &r.Kind
		}
	}
	return out, nil
}

func (s *Store) ExportOutcomes(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]commercial.Outcome, error) {
	var rows []sqlcgen.TenderOutcome
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportTenderOutcomes(ctx, sqlcgen.ExportTenderOutcomesParams{TenantID: tenantID, CursorID: pg.UUID(after), PageSize: int32(limit)})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]commercial.Outcome, len(rows))
	for i, r := range rows {
		out[i] = outcome(r)
	}
	return out, nil
}
