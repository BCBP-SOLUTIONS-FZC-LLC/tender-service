package lifecycle

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func (s *Store) Exists(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, bool, error) {
	var row sqlcgen.GetTenderExistsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenderExists(ctx, sqlcgen.GetTenderExistsParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, !lifecycle.State(row.State).Closed(), nil
}

func (s *Store) RestrictedForRepublish(ctx context.Context, tenantID, afterID uuid.UUID, limit int) (map[uuid.UUID]int64, error) {
	var rows []sqlcgen.ListRestrictedTendersForRepublishRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListRestrictedTendersForRepublish(ctx, sqlcgen.ListRestrictedTendersForRepublishParams{
			TenantID: tenantID, AfterID: afterID, PageSize: int32(limit),
		})
		return e
	})
	out := make(map[uuid.UUID]int64, len(rows))
	for _, r := range rows {
		out[r.ID] = r.ChainSeq
	}
	return out, err
}

func (s *Store) TendersByIDs(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]lifecycle.Tender, error) {
	var rows []sqlcgen.ListTendersByIdsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListTendersByIds(ctx, sqlcgen.ListTendersByIdsParams{TenantID: tenantID, Ids: pg.UUIDs(ids)})
		return e
	})
	out := make([]lifecycle.Tender, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.Tender{
			ID: r.ID, TenantID: tenantID, State: lifecycle.State(r.State), Title: r.Title, ClientID: pg.FromUUID(r.ClientID),
			ClientName: pg.FromText(r.ClientName), Restricted: r.Restricted, SharedDepartmentIDs: r.SharedDepartmentIds,
			SubmissionDeadline: pg.FromTimestamp(r.SubmissionDeadline), RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
		}
		if r.HeldFromState.Valid {
			s := lifecycle.State(r.HeldFromState.TenderState)
			out[i].HeldFromState = &s
		}
	}
	return out, err
}

func (s *Store) WithDepartmentStanding(ctx context.Context, tenantID uuid.UUID, ids, departments []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 || len(departments) == 0 {
		return nil, nil
	}
	var out []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListTenderIdsWithDepartmentStanding(ctx, sqlcgen.ListTenderIdsWithDepartmentStandingParams{
			TenantID: tenantID, Ids: pg.UUIDs(ids), CallerDepartmentIds: pg.UUIDs(departments),
		})
		return e
	})
	return out, err
}
