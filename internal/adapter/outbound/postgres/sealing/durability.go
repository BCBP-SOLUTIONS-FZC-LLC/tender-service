package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var _ portseal.DurabilityStore = (*Store)(nil)

func (s *Store) ShardTenants(ctx context.Context, shard int) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ClaimDurabilityShardTenants(ctx, int32(shard)) //nolint:gosec // a shard number below 24
		return e
	})
	return out, err
}

func (s *Store) DurableArtifacts(ctx context.Context, tenantID uuid.UUID, sealedBefore time.Time, after *uuid.UUID, limit int) ([]portseal.DurableArtifact, error) {
	var out []portseal.DurableArtifact
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, e := q.ListSealedArtifactsForDurabilityCheck(ctx, sqlcgen.ListSealedArtifactsForDurabilityCheckParams{
			TenantID: tenantID, SealedBefore: sealedBefore, CursorID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // a page size
		})
		for _, r := range rows {
			out = append(out, portseal.DurableArtifact{ID: r.ID, ObjectKey: r.SealedObjectKey.String})
		}
		return e
	})
	return out, err
}

func (s *Store) ArtifactsDueForRehash(ctx context.Context, tenantID uuid.UUID, day int, after *uuid.UUID, limit int) ([]portseal.DurableArtifact, error) {
	var out []portseal.DurableArtifact
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, e := q.ListArtifactsDueForRehash(ctx, sqlcgen.ListArtifactsDueForRehashParams{
			TenantID: tenantID, Day: int32(day), AfterID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // a day below 364 and a page size
		})
		for _, r := range rows {
			out = append(out, portseal.DurableArtifact{ID: r.ID, ObjectKey: r.SealedObjectKey.String})
		}
		return e
	})
	return out, err
}

func (s *Store) DurableRecords(ctx context.Context, tenantID uuid.UUID, sealedBefore time.Time, after *uuid.UUID, limit int) ([]portseal.DurableRecord, error) {
	var out []portseal.DurableRecord
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, e := q.ListSubmissionRecordsForDurabilityCheck(ctx, sqlcgen.ListSubmissionRecordsForDurabilityCheckParams{
			TenantID: tenantID, SealedBefore: sealedBefore, CursorID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // a page size
		})
		for _, r := range rows {
			out = append(out, portseal.DurableRecord{ID: r.ID, ObjectKey: r.SealedObjectKey})
		}
		return e
	})
	return out, err
}

func (s *Store) RecordsDueForRehash(ctx context.Context, tenantID uuid.UUID, day int, after *uuid.UUID, limit int) ([]portseal.DurableRecord, error) {
	var out []portseal.DurableRecord
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, e := q.ListSubmissionRecordsDueForRehash(ctx, sqlcgen.ListSubmissionRecordsDueForRehashParams{
			TenantID: tenantID, Day: int32(day), AfterID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // a day below 364 and a page size
		})
		for _, r := range rows {
			out = append(out, portseal.DurableRecord{ID: r.ID, ObjectKey: r.SealedObjectKey})
		}
		return e
	})
	return out, err
}

func (s *Store) ArtifactsWithoutEntry(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListArtifactsWithoutEntry(ctx, sqlcgen.ListArtifactsWithoutEntryParams{TenantID: tenantID, ArtifactIds: texts(ids)})
		return e
	})
	return out, err
}

func (s *Store) ObjectsWithoutEntry(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListObjectsWithoutEntry(ctx, sqlcgen.ListObjectsWithoutEntryParams{TenantID: tenantID, ObjectIds: texts(ids)})
		return e
	})
	return out, err
}

func (s *Store) PurgedTenders(ctx context.Context, tenantID uuid.UUID, tenders []uuid.UUID) ([]uuid.UUID, error) {
	names := texts(tenders)
	var out []uuid.UUID
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListPurgedTenders(ctx, sqlcgen.ListPurgedTendersParams{TenantID: tenantID, TenderIds: names})
		return e
	})
	return out, err
}

// texts names the ids as the text arrays the queries take, which the pooled connections encode.
func texts(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
