package lifecycle

import (
	"context"
	"fmt"
	"path"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.ExportReader = (*Store)(nil)

func (s *Store) ChainHeads(ctx context.Context, tenantID uuid.UUID) ([]portlc.ExportChainHead, error) {
	var rows []sqlcgen.ExportChainHeadsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportChainHeads(ctx, tenantID)
		return e
	})
	out := make([]portlc.ExportChainHead, len(rows))
	for i, r := range rows {
		out[i] = portlc.ExportChainHead{ChainKey: r.ChainKey, LastSeq: r.LastSeq, LastHash: r.LastHash}
	}
	return out, err
}

func (s *Store) EvidencePage(ctx context.Context, tenantID, chainKey uuid.UUID, afterSeq int64, limit int) ([]portlc.ExportEntry, error) {
	var rows []sqlcgen.ExportEvidencePageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportEvidencePage(ctx, sqlcgen.ExportEvidencePageParams{TenantID: tenantID, ChainKey: chainKey, AfterSeq: afterSeq, Batch: int32(limit)}) //nolint:gosec // a page size
		return e
	})
	out := make([]portlc.ExportEntry, len(rows))
	for i, r := range rows {
		out[i] = portlc.ExportEntry{
			ID: r.ID, OccurredAt: r.OccurredAt, Seq: r.Seq, EntryType: r.EntryType, ActorKind: r.ActorKind, ActorSubjectID: r.ActorSubjectID,
			ActorSubAtTime: pg.FromText(r.ActorSubAtTime), TraceID: pg.FromText(r.TraceID), Payload: r.Payload, CausedByEntry: pg.FromUUID(r.CausedByEntryID),
			PrevHash: r.PrevHash, Hash: r.Hash, TextProtected: pg.FromText(r.TextProtected), TextSHA256: pg.FromText(r.TextSha256),
			TextAuthor: pg.FromUUID(r.TextAuthor), TextErasedAt: pg.FromTimestamp(r.TextErasedAt),
		}
	}
	return out, err
}

func (s *Store) ChecksPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportCheck, error) {
	var rows []sqlcgen.ExportIntegrityChecksRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportIntegrityChecks(ctx, sqlcgen.ExportIntegrityChecksParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a page size
		return e
	})
	out := make([]portlc.ExportCheck, len(rows))
	for i, r := range rows {
		c := portlc.ExportCheck{
			ID: r.ID, Kind: r.Kind, ChainKey: pg.FromUUID(r.ChainKey), StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
			HeadsHash: pg.FromText(r.HeadsHash), AnchorRef: pg.FromText(r.AnchorRef), AnchorToken: r.AnchorToken,
		}
		if r.Result.Valid {
			result := string(r.Result.VerificationResult)
			c.Result = &result
		}
		if r.FirstBadSeq.Valid {
			c.FirstBadSeq = &r.FirstBadSeq.Int64
		}
		if r.ChainCount.Valid {
			c.ChainCount = &r.ChainCount.Int32
		}
		out[i] = c
	}
	return out, err
}

// RowsPage reads one of the tables of lifecycle.ExportTables; any other name is refused before a query is chosen.
func (s *Store) RowsPage(ctx context.Context, table string, tenantID, after uuid.UUID, limit int) ([]portlc.ExportRow, error) {
	n := int32(limit) //nolint:gosec // a page size
	var out []portlc.ExportRow
	add := func(id uuid.UUID, body []byte, protected string) {
		out = append(out, portlc.ExportRow{ID: id, Body: body, Protected: protected})
	}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		switch table {
		case "tender":
			rows, err := q.ExportTenderRows(ctx, sqlcgen.ExportTenderRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, textOf(r.Protected))
			}
			return err
		case "decision_record":
			rows, err := q.ExportDecisionRecordRows(ctx, sqlcgen.ExportDecisionRecordRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, r.Protected)
			}
			return err
		case "decision_approval":
			rows, err := q.ExportDecisionApprovalRows(ctx, sqlcgen.ExportDecisionApprovalRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, "")
			}
			return err
		case "counterparty_response":
			rows, err := q.ExportCounterpartyResponseRows(ctx, sqlcgen.ExportCounterpartyResponseRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, textOf(r.Protected))
			}
			return err
		case "tender_outcome":
			rows, err := q.ExportTenderOutcomeRows(ctx, sqlcgen.ExportTenderOutcomeRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, "")
			}
			return err
		case "submission_record":
			rows, err := q.ExportSubmissionRecordRows(ctx, sqlcgen.ExportSubmissionRecordRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, "")
			}
			return err
		case "artifact":
			rows, err := q.ExportArtifactRows(ctx, sqlcgen.ExportArtifactRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, textOf(r.Protected))
			}
			return err
		case "document_version":
			rows, err := q.ExportDocumentVersionRows(ctx, sqlcgen.ExportDocumentVersionRowsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				add(r.ID, r.Body, "")
			}
			return err
		}
		return fmt.Errorf("export table %q is not one the export carries", table)
	})
	return out, err
}

// documentKeyRow is the row whose data key wraps the version's bytes: the one the last segment of its object key names
// (LLD §7.2.19 step 10, documents Version.KeyRowID).
func documentKeyRow(id uuid.UUID, objectKey string) uuid.UUID {
	if row, err := uuid.Parse(path.Base(objectKey)); err == nil {
		return row
	}
	return id
}

func textOf(t pgtype.Text) string { return t.String }

func (s *Store) DocumentsPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	var rows []sqlcgen.ExportDocumentObjectsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportDocumentObjects(ctx, sqlcgen.ExportDocumentObjectsParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a page size
		return e
	})
	out := make([]portlc.ExportDocument, len(rows))
	for i, r := range rows {
		tender := pg.FromUUID(r.TenderID)
		d := portlc.ExportDocument{ID: r.ID, TenderID: tender, ObjectKey: r.ObjectKey, KeyRowID: documentKeyRow(r.ID, r.ObjectKey), SizeBytes: r.SizeBytes,
			ContentHash: r.ContentHash, ScanState: r.ScanState}
		if s := pg.FromText(r.ObjectVersionID); s != nil {
			d.ObjectVersionID = *s
		}
		if s := pg.FromText(r.WrappedDataKey); s != nil {
			d.WrappedDataKey = *s
		}
		out[i] = d
	}
	return out, err
}

func (s *Store) FilesPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	var rows []sqlcgen.ExportContentFilesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ExportContentFiles(ctx, sqlcgen.ExportContentFilesParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a page size
		return e
	})
	out := make([]portlc.ExportDocument, len(rows))
	for i, r := range rows {
		d := portlc.ExportDocument{ID: r.ID, ObjectKey: r.ObjectKey, KeyRowID: r.ID, SizeBytes: r.SizeBytes, ContentHash: r.ContentHash,
			ScanState: r.ScanState}
		if bound := pg.FromUUID(r.BoundVersionID); bound != nil {
			d.KeyRowID = *bound
		}
		if v := pg.FromText(r.ObjectVersionID); v != nil {
			d.ObjectVersionID = *v
		}
		if v := pg.FromText(r.WrappedDataKey); v != nil {
			d.WrappedDataKey = *v
		}
		out[i] = d
	}
	return out, err
}

func (s *Store) SealedPage(ctx context.Context, kind string, tenantID, after uuid.UUID, limit int) ([]portlc.ExportSealed, error) {
	n := int32(limit) //nolint:gosec // a page size
	var out []portlc.ExportSealed
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		switch kind {
		case lifecycle.SealedArtifact:
			rows, err := q.ExportSealedArtifacts(ctx, sqlcgen.ExportSealedArtifactsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				out = append(out, portlc.ExportSealed{ID: r.ID, ObjectKey: r.ObjectKey, SealedHash: r.SealedHash, FileState: r.FileState})
			}
			return err
		case lifecycle.SealedSubmission:
			rows, err := q.ExportSealedSubmissions(ctx, sqlcgen.ExportSealedSubmissionsParams{TenantID: tenantID, AfterID: after, Batch: n})
			for _, r := range rows {
				out = append(out, portlc.ExportSealed{ID: r.ID, ObjectKey: r.ObjectKey, SealedHash: r.SealedHash})
			}
			return err
		}
		return fmt.Errorf("sealed kind %q is not one the export carries", kind)
	})
	return out, err
}
