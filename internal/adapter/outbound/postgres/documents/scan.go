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

var (
	_ portdoc.ScanStore  = (*Store)(nil)
	_ portdoc.SweepStore = (*Store)(nil)
)

func (s *Store) ClaimScans(ctx context.Context, batch int, lease time.Duration) ([]portdoc.VersionRef, error) {
	var out []portdoc.VersionRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ClaimDocumentScans(ctx, sqlcgen.ClaimDocumentScansParams{Batch: int32(batch), LeaseSeconds: int32(lease.Seconds())}) //nolint:gosec // bounded
		out = make([]portdoc.VersionRef, len(rows))
		for i, r := range rows {
			out[i] = portdoc.VersionRef{TenantID: r.TenantID, VersionID: r.DocumentVersionID}
		}
		return err
	})
	return out, err
}

func (s *Store) ClaimSwept(ctx context.Context, batch int) ([]portdoc.SweptRef, error) {
	var out []portdoc.SweptRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ClaimSweptBytes(ctx, int32(batch)) //nolint:gosec // bounded
		out = make([]portdoc.SweptRef, len(rows))
		for i, r := range rows {
			out[i] = portdoc.SweptRef{TenantID: r.TenantID, Kind: r.TargetKind, VersionID: r.VersionID}
		}
		return err
	})
	return out, err
}

func (s *Store) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		now, err = q.DatabaseNow(ctx)
		return err
	})
	return now, err
}

func (s *Store) OldestPendingScanAge(ctx context.Context) (time.Duration, error) {
	var age float64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		age, err = q.OldestPendingScanAge(ctx)
		return err
	})
	return time.Duration(age * float64(time.Second)), err
}

func (s *Store) OpenScanRequest(ctx context.Context, tenantID, versionID, requestID uuid.UUID, objectVersionID string) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		if row, err = q.OpenScanRequest(ctx, sqlcgen.OpenScanRequestParams{
			TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID), ObjectVersionID: pg.Text(&objectVersionID),
		}); err != nil {
			return err
		}
		return q.InsertScanRequest(ctx, sqlcgen.InsertScanRequestParams{
			TenantID: tenantID, RequestID: requestID, TargetKind: sqlcgen.ScanTargetKind(documents.TargetDocumentVersion), TargetID: versionID,
			// The scan reads the staging object, and its answer names that key.
			ObjectKey: documents.StagingKey(tenantID, versionID), ObjectVersionID: objectVersionID, ContentHash: row.ContentHash, Attempt: row.ScanAttempts + 1,
		})
	})
	return one(row, err)
}

func (s *Store) ScanRequest(ctx context.Context, tenantID, requestID uuid.UUID) (documents.ScanRequestRecord, error) {
	var out documents.ScanRequestRecord
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		r, err := q.GetScanRequest(ctx, sqlcgen.GetScanRequestParams{TenantID: tenantID, RequestID: requestID})
		out = documents.ScanRequestRecord{
			RequestID: r.RequestID, TargetKind: r.TargetKind, TargetID: r.TargetID, ObjectKey: r.ObjectKey,
			ObjectVersionID: r.ObjectVersionID, ContentHash: r.ContentHash,
		}
		return err
	})
	return out, notFound(err)
}

func (s *Store) RecordScanVerdict(ctx context.Context, tenantID, requestID uuid.UUID, verdict documents.ScanState, reason string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		params := sqlcgen.RecordScanRequestVerdictParams{TenantID: tenantID, RequestID: requestID, Verdict: sqlcgen.DocumentScanState(verdict)}
		if reason != "" {
			params.Reason = pg.Text(&reason)
		}
		return q.RecordScanRequestVerdict(ctx, params)
	})
}

func (s *Store) MarkScanAccepted(ctx context.Context, tenantID, versionID, requestID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.MarkScanAccepted(ctx, sqlcgen.MarkScanAcceptedParams{TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID)})
	})
}

func (s *Store) ScheduleScan(ctx context.Context, tenantID, versionID uuid.UUID, delay time.Duration) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ScheduleScan(ctx, sqlcgen.ScheduleScanParams{TenantID: tenantID, ID: versionID, DelaySeconds: delay.Seconds()})
	})
}

func (s *Store) EndScanAttempt(ctx context.Context, tenantID, versionID, requestID uuid.UUID, counted bool) (int, error) {
	var n int32
	var add int32
	if counted {
		add = 1
	}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.EndScanAttempt(ctx, sqlcgen.EndScanAttemptParams{TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID), Counted: add})
		return err
	})
	return int(n), notFound(err)
}

func (s *Store) LockPendingSharers(ctx context.Context, tenantID uuid.UUID, objectKey string) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		rows, err = q.LockPendingSharers(ctx, sqlcgen.LockPendingSharersParams{TenantID: tenantID, ObjectKey: objectKey})
		return err
	})
	return many(rows), err
}

func (s *Store) MarkScanClean(ctx context.Context, tenantID, versionID uuid.UUID, engine string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.MarkScanClean(ctx, sqlcgen.MarkScanCleanParams{TenantID: tenantID, ID: versionID, Engine: text(engine)})
	})
}

func (s *Store) BlockVersion(ctx context.Context, tenantID, versionID uuid.UUID, b portdoc.Block) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		row, err = q.BlockScannedVersion(ctx, sqlcgen.BlockScannedVersionParams{
			TenantID: tenantID, ID: versionID, State: sqlcgen.DocumentScanState(b.State), Reason: text(b.Reason),
			Threats: b.Threats, Engine: text(b.Engine),
		})
		return err
	})
	return one(row, err)
}

func (s *Store) UninfectedContent(ctx context.Context, tenantID uuid.UUID, hash string) ([]portdoc.ContentRef, error) {
	var out []portdoc.ContentRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListUninfectedContent(ctx, sqlcgen.ListUninfectedContentParams{TenantID: tenantID, ContentHash: hash})
		out = make([]portdoc.ContentRef, len(rows))
		for i, r := range rows {
			out[i] = portdoc.ContentRef{Kind: r.TargetKind, ID: r.ID, TenderID: pg.FromUUID(r.TenderID)}
		}
		return err
	})
	return out, err
}

func (s *Store) ContentTarget(ctx context.Context, tenantID, versionID uuid.UUID) (portdoc.ContentTarget, error) {
	var out portdoc.ContentTarget
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		r, err := q.GetContentScanTarget(ctx, sqlcgen.GetContentScanTargetParams{TenantID: tenantID, ID: versionID})
		out = portdoc.ContentTarget{ID: r.ID, TenderID: r.TenderID, ScanState: documents.ScanState(r.ScanState)}
		return err
	})
	return out, notFound(err)
}

func (s *Store) ClearContent(ctx context.Context, tenantID, versionID uuid.UUID, engine string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ClearScannedContent(ctx, sqlcgen.ClearScannedContentParams{TenantID: tenantID, ID: versionID, Engine: text(engine)})
	})
}

func (s *Store) BlockContent(ctx context.Context, tenantID, versionID uuid.UUID, b portdoc.Block) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.BlockScannedContent(ctx, sqlcgen.BlockScannedContentParams{
			TenantID: tenantID, ID: versionID, State: sqlcgen.DocumentScanState(b.State), Reason: text(b.Reason),
			Threats: b.Threats, Engine: text(b.Engine),
		})
	})
}

func (s *Store) Uploader(ctx context.Context, tenantID, chainKey, versionID uuid.UUID) (*uuid.UUID, error) {
	var id uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		id, err = q.FindUploader(ctx, sqlcgen.FindUploaderParams{TenantID: tenantID, ChainKey: chainKey, VersionID: versionID})
		return err
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return nil, nil
	}
	if err != nil || id == uuid.Nil {
		return nil, err
	}
	return &id, nil
}

func (s *Store) SweptContent(ctx context.Context, tenantID, versionID uuid.UUID) (portdoc.SweptFile, error) {
	var out portdoc.SweptFile
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		r, err := q.GetSweptContent(ctx, sqlcgen.GetSweptContentParams{TenantID: tenantID, ID: versionID})
		out = portdoc.SweptFile{ObjectKey: r.ObjectKey, UploadID: pg.FromText(r.EncryptionUploadID), State: documents.ScanState(r.ScanState)}
		return err
	})
	return out, notFound(err)
}

func (s *Store) MarkBytesRemoved(ctx context.Context, tenantID uuid.UUID, kind string, versionID uuid.UUID, state documents.ScanState) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		if kind == documents.TargetContentVersion {
			return q.MarkContentBytesRemoved(ctx, sqlcgen.MarkContentBytesRemovedParams{TenantID: tenantID, ID: versionID, State: sqlcgen.DocumentScanState(state)})
		}
		return q.MarkBytesRemoved(ctx, sqlcgen.MarkBytesRemovedParams{TenantID: tenantID, ID: versionID, State: sqlcgen.DocumentScanState(state)})
	})
}

// DeleteOrphanScanRequests removes the requests no file of their tenant needs, under the retention purge role.
func (s *Store) DeleteOrphanScanRequests(ctx context.Context, batch int) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.DeleteOrphanScanRequests(ctx, int32(batch)) //nolint:gosec // bounded
		return err
	})
	return int(n), err
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func notFound(err error) error {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return documents.ErrNotFound
	}
	return err
}
