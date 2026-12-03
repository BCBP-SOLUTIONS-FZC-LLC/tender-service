package lifecycle

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, !lifecycle.State(row.State).Closed(), nil
}

func (s *Store) RestrictedForRepublish(ctx context.Context, tenantID uuid.UUID) (map[uuid.UUID]int64, error) {
	var rows []sqlcgen.ListRestrictedTendersForRepublishRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListRestrictedTendersForRepublish(ctx, tenantID)
		return e
	})
	out := make(map[uuid.UUID]int64, len(rows))
	for _, r := range rows {
		out[r.ID] = r.ChainSeq
	}
	return out, err
}
