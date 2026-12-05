package documents

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.AddendumAcknowledger = (*Store)(nil)

func (s *Store) AddendumAcks(ctx context.Context, tenantID, tenderID uuid.UUID) ([]documents.AddendumAck, error) {
	var rows []sqlcgen.ListAddendumAcksRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListAddendumAcks(ctx, sqlcgen.ListAddendumAcksParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	out := make([]documents.AddendumAck, len(rows))
	for i, r := range rows {
		out[i] = documents.AddendumAck{VersionID: r.ID, Mark: pg.FromText(r.AddendumAcknowledgedMark), MarkedBy: pg.FromUUID(r.AddendumAcknowledgedBy),
			MarkedAt: pg.FromTimestamp(r.AddendumAcknowledgedAt), Revision: r.RecordVersion}
	}
	return out, err
}

func (s *Store) AddendumAckForUpdate(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (documents.AddendumAck, error) {
	var row sqlcgen.GetAddendumAckForUpdateRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetAddendumAckForUpdate(ctx, sqlcgen.GetAddendumAckForUpdateParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), ID: versionID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return documents.AddendumAck{}, documents.ErrNotFound
	}
	return documents.AddendumAck{VersionID: row.ID, Mark: pg.FromText(row.AddendumAcknowledgedMark), MarkedBy: pg.FromUUID(row.AddendumAcknowledgedBy),
		MarkedAt: pg.FromTimestamp(row.AddendumAcknowledgedAt), Revision: row.RecordVersion}, err
}

func (s *Store) SetAddendumMark(ctx context.Context, tenantID, versionID uuid.UUID, mark *string, by uuid.UUID, at time.Time) (int64, error) {
	var revision int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		revision, e = q.SetAddendumAck(ctx, sqlcgen.SetAddendumAckParams{
			Mark: pg.Text(mark), MarkedBy: pgtype.UUID{Bytes: by, Valid: true}, MarkedAt: pgtype.Timestamptz{Time: at, Valid: true},
			TenantID: tenantID, ID: versionID,
		})
		return e
	})
	return revision, err
}

// AcknowledgeAddendum marks the addendum version supplied in the caller's transaction.
func (s *Store) AcknowledgeAddendum(ctx context.Context, tenantID, tenderID, versionID, by uuid.UUID, at time.Time) (bool, error) {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.AcknowledgeAddendum(ctx, sqlcgen.AcknowledgeAddendumParams{
			MarkedBy: pgtype.UUID{Bytes: by, Valid: true}, MarkedAt: pgtype.Timestamptz{Time: at, Valid: true},
			TenantID: tenantID, TenderID: pg.UUID(&tenderID), ID: versionID,
		})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
