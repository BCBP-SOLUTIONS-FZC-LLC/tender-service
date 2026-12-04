package documents

import (
	"context"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.IngestStore = (*Store)(nil)

func (s *Store) IngestMoveAllowed(ctx context.Context, from, to documents.IngestState) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.IngestMoveAllowed(ctx, sqlcgen.IngestMoveAllowedParams{FromState: string(from), ToState: string(to)})
		return e
	})
	return ok, err
}

func (s *Store) MoveIngest(ctx context.Context, tenantID, versionID uuid.UUID, m portdoc.IngestMove) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	failures := pgtype.Int4{}
	if m.Failures != nil {
		failures = pgtype.Int4{Int32: int32(*m.Failures), Valid: true} //nolint:gosec // a failure count
	}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetIngestState(ctx, sqlcgen.SetIngestStateParams{
			ToState: sqlcgen.IngestState(m.To), IngestStage: pg.Text(m.Stage), FailureCount: failures,
			QuarantineReason: pg.Text(m.Reason), TenantID: tenantID, ID: versionID, FromState: sqlcgen.IngestState(m.From),
		})
		return e
	})
	return one(row, err)
}

func (s *Store) RaiseRoleReindexed(ctx context.Context, tenantID, versionID uuid.UUID, roleVersion int) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.RaiseRoleReindexed(ctx, sqlcgen.RaiseRoleReindexedParams{
			RoleVersion: int32(roleVersion), TenantID: tenantID, ID: versionID, //nolint:gosec // a role number
		})
	})
}

func (s *Store) SetRoleByProposal(ctx context.Context, tenantID, versionID uuid.UUID, role string, confidence float64) (documents.Version, error) {
	conf, err := pg.Numeric(ptr(strconv.FormatFloat(confidence, 'f', 3, 64)))
	if err != nil {
		return documents.Version{}, err
	}
	var row sqlcgen.DocumentVersion
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetRoleByProposal(ctx, sqlcgen.SetRoleByProposalParams{
			DocumentRole: role, RoleConfidence: conf, TenantID: tenantID, ID: versionID,
		})
		return e
	})
	return one(row, err)
}
