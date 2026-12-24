package documents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// Files is the scan and encryption columns of Deliverable file versions, read across modules (LLD §1.3, §7.3.7).
type Files struct{ s *Store }

func (s *Store) Files() *Files { return &Files{s: s} }

var _ portdoc.FileStore = (*Files)(nil)

func file(c sqlcgen.ContentVersion, tenderID uuid.UUID) documents.Version {
	v := documents.Version{
		File: true, ID: c.ID, TenantID: c.TenantID, TenderID: &tenderID, ObjectKey: c.ObjectKey, ContentHash: c.ContentHash,
		SizeBytes: c.SizeBytes.Int64, ScanState: documents.ScanState(c.ScanState.DocumentScanState),
		ScanClearedAt: pg.FromTimestamp(c.ScanClearedAt), ScanRequestID: pg.FromUUID(c.ScanRequestID),
		ScanRequestedAt: pg.FromTimestamp(c.ScanRequestedAt), ScanAcceptedAt: pg.FromTimestamp(c.ScanAcceptedAt),
		ScanObjectVersionID: pg.FromText(c.ScanObjectVersionID), ScanAttempts: int(c.ScanAttempts),
		Attempts: int(c.EncryptionAttempts), UploadID: pg.FromText(c.EncryptionUploadID), PendingKey: pg.FromText(c.EncryptionWrappedKeyPending),
		StagingVersion: pg.FromText(c.EncryptionStagingVersion), WrappedDataKey: pg.FromText(c.WrappedDataKey),
		ObjectVersionID: pg.FromText(c.ObjectVersionID),
	}
	return v
}

func (f *Files) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var out documents.Version
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		r, err := q.GetContentFile(ctx, sqlcgen.GetContentFileParams{TenantID: tenantID, ID: versionID})
		out = file(r.ContentVersion, r.TenderID)
		return err
	})
	if err != nil {
		return documents.Version{}, notFound(err)
	}
	return out, nil
}

func (f *Files) GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var out documents.Version
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		r, err := q.LockContentFile(ctx, sqlcgen.LockContentFileParams{TenantID: tenantID, ID: versionID})
		out = file(r.ContentVersion, r.TenderID)
		return err
	})
	if err != nil {
		return documents.Version{}, notFound(err)
	}
	return out, nil
}

func (f *Files) OpenScanRequest(ctx context.Context, tenantID, versionID, requestID uuid.UUID, objectVersionID string) (documents.Version, error) {
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.OpenContentScanRequest(ctx, sqlcgen.OpenContentScanRequestParams{
			TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID), ObjectVersionID: pg.Text(&objectVersionID),
		})
		if err != nil {
			return err
		}
		v := file(row, uuid.Nil)
		return q.InsertScanRequest(ctx, sqlcgen.InsertScanRequestParams{
			TenantID: tenantID, RequestID: requestID, TargetKind: sqlcgen.ScanTargetKind(documents.TargetContentVersion), TargetID: versionID,
			ObjectKey: documents.StagingKey(tenantID, v.KeyRowID()), ObjectVersionID: objectVersionID, ContentHash: row.ContentHash,
			Attempt: row.ScanAttempts + 1,
		})
	})
	if err != nil {
		return documents.Version{}, notFound(err)
	}
	return f.Get(ctx, tenantID, versionID)
}

func (f *Files) MarkScanAccepted(ctx context.Context, tenantID, versionID, requestID uuid.UUID) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.MarkContentScanAccepted(ctx, sqlcgen.MarkContentScanAcceptedParams{TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID)})
	})
}

func (f *Files) ScheduleScan(ctx context.Context, tenantID, versionID uuid.UUID, delay time.Duration) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ScheduleContentScan(ctx, sqlcgen.ScheduleContentScanParams{TenantID: tenantID, ID: versionID, DelaySeconds: delay.Seconds()})
	})
}

func (f *Files) EndScanAttempt(ctx context.Context, tenantID, versionID, requestID uuid.UUID, counted bool) (int, error) {
	var n, add int32
	if counted {
		add = 1
	}
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.EndContentScanAttempt(ctx, sqlcgen.EndContentScanAttemptParams{TenantID: tenantID, ID: versionID, RequestID: pg.UUID(&requestID), Counted: add})
		return err
	})
	return int(n), notFound(err)
}

func (f *Files) LockPendingSharers(ctx context.Context, tenantID uuid.UUID, objectKey string) ([]documents.Version, error) {
	var out []documents.Version
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, err := q.LockPendingContentSharers(ctx, sqlcgen.LockPendingContentSharersParams{TenantID: tenantID, ObjectKey: objectKey})
		out = make([]documents.Version, len(rows))
		for i, r := range rows {
			out[i] = file(r.ContentVersion, r.TenderID)
		}
		return err
	})
	return out, err
}

func (f *Files) MarkScanClean(ctx context.Context, tenantID, versionID uuid.UUID, engine string) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ClearScannedContent(ctx, sqlcgen.ClearScannedContentParams{TenantID: tenantID, ID: versionID, Engine: text(engine)})
	})
}

func (f *Files) StartEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, wrappedKey, stagingVersion string) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return written(q.StartContentEncryption(ctx, sqlcgen.StartContentEncryptionParams{
			UploadID: pg.Text(&uploadID), WrappedKey: pg.Text(&wrappedKey), StagingVersion: pg.Text(&stagingVersion),
			TenantID: tenantID, ID: versionID,
		}))
	})
}

func (f *Files) ClearEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ClearContentEncryptionUpload(ctx, sqlcgen.ClearContentEncryptionUploadParams{TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID)})
	})
}

func (f *Files) AdvanceEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string, nextPart int) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return written(q.AdvanceContentEncryptionPart(ctx, sqlcgen.AdvanceContentEncryptionPartParams{
			NextPart: pgtype.Int4{Int32: int32(nextPart), Valid: true}, //nolint:gosec // a part number
			TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID),
		}))
	})
}

func (f *Files) CompleteFileEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, objectVersionID string, keyVersion int) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var err error
		ids, err = q.CompleteContentEncryption(ctx, sqlcgen.CompleteContentEncryptionParams{
			ObjectVersionID: pg.Text(&objectVersionID), DataKeyVersion: pgtype.Int4{Int32: int32(keyVersion), Valid: true}, //nolint:gosec // a key version
			TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID),
		})
		return err
	})
	if err == nil && len(ids) == 0 {
		err = documents.ErrNotFound
	}
	return ids, err
}

func (f *Files) FailEncryption(ctx context.Context, tenantID, versionID uuid.UUID, next time.Time) (int, error) {
	var n int32
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.FailContentEncryption(ctx, sqlcgen.FailContentEncryptionParams{NextAttemptAt: pg.Timestamp(&next), TenantID: tenantID, ID: versionID})
		return err
	})
	return int(n), notFound(err)
}

func (f *Files) ResetEncryption(ctx context.Context, tenantID, versionID uuid.UUID) error {
	return f.s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ResetContentEncryptionAttempts(ctx, sqlcgen.ResetContentEncryptionAttemptsParams{TenantID: tenantID, ID: versionID})
	})
}
