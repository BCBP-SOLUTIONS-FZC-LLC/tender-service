package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.CopyStore = (*Store)(nil)

func (s *Store) EnsureState(ctx context.Context, tenantID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error { return q.EnsureCompanyCopyState(ctx, tenantID) })
}

func (s *Store) LockState(ctx context.Context, tenantID uuid.UUID) (commercial.CopyState, error) {
	var out commercial.CopyState
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockCompanyCopyState(ctx, tenantID)
		out = commercial.CopyState{RestoreEpoch: int(row.RestoreEpoch), WantedEpoch: int(row.WantedEpoch)}
		return err
	})
	return out, err
}

func (s *Store) SetFirstEpoch(ctx context.Context, tenantID uuid.UUID, epoch int) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetCompanyCopyFirstEpoch(ctx, sqlcgen.SetCompanyCopyFirstEpochParams{Epoch: int32(epoch), TenantID: tenantID})
	})
}

func (s *Store) RequestResync(ctx context.Context, tenantID uuid.UUID, wantedEpoch int) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.RequestCompanyCopyResync(ctx, sqlcgen.RequestCompanyCopyResyncParams{WantedEpoch: int32(wantedEpoch), TenantID: tenantID})
	})
}

// Upsert writes the record; a change the guards refuse matches no row and changes nothing.
func (s *Store) Upsert(ctx context.Context, tenantID uuid.UUID, epoch int, r commercial.CopyRecord) error {
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error {
		q := sqlcgen.New(db)
		var err error
		switch {
		case r.Client != nil:
			c := r.Client
			_, err = q.UpsertClientCopy(ctx, sqlcgen.UpsertClientCopyParams{
				ID: c.ID, TenantID: tenantID, Name: c.Name, Kind: c.Kind, Sector: pg.Text(c.Sector), Region: pg.Text(c.Region),
				PackagingRules: json.RawMessage(c.PackagingRules), ArchivedAt: pg.Timestamp(c.ArchivedAt), SourceVersion: c.RecordVersion, RestoreEpoch: int32(epoch),
			})
		case r.Vendor != nil:
			v := r.Vendor
			approvals, merr := json.Marshal(nonNil(v.ClientApprovals))
			if merr != nil {
				return merr
			}
			_, err = q.UpsertVendorCopy(ctx, sqlcgen.UpsertVendorCopyParams{
				ID: v.ID, TenantID: tenantID, Name: v.Name, ClientApprovals: approvals, PrequalifiedUntil: date(v.PrequalifiedUntil),
				PrequalificationDocumentIds: pg.UUIDs(v.PrequalificationDocumentIDs), ArchivedAt: pg.Timestamp(v.ArchivedAt),
				SourceVersion: v.RecordVersion, RestoreEpoch: int32(epoch),
			})
		case r.Library != nil:
			l := r.Library
			_, err = q.UpsertLibraryItemCopy(ctx, sqlcgen.UpsertLibraryItemCopyParams{
				ID: l.ID, TenantID: tenantID, ItemID: l.ItemID, VersionNo: int32(l.VersionNo), Kind: sqlcgen.LibraryKind(l.Kind),
				ClientID: pg.UUID(l.ClientID), ValidUntil: date(l.ValidUntil), ReviewBy: date(l.ReviewBy),
				DocumentVersionIds: pg.UUIDs(l.DocumentVersionIDs), Retired: l.Retired, RestoreEpoch: int32(epoch),
			})
		default:
			return errors.New("commercial: copy record names no client, vendor or library version")
		}
		return err
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return nil
	}
	return err
}

func (s *Store) ClaimResyncs(ctx context.Context, batch int, lease time.Duration) ([]portcomm.ResyncClaim, error) {
	var out []portcomm.ResyncClaim
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ClaimCompanyCopyResyncs(ctx, sqlcgen.ClaimCompanyCopyResyncsParams{Batch: int32(batch), LeaseSeconds: seconds(lease)})
		for _, r := range rows {
			out = append(out, portcomm.ResyncClaim{TenantID: r.TenantID, TargetEpoch: int(r.TargetEpoch), ClaimedAt: r.ClaimedAt})
		}
		return err
	})
	return out, err
}

// ExtendResyncLease runs outside a transaction, so it sets the tenant for row-level security itself.
func (s *Store) ExtendResyncLease(ctx context.Context, tenantID uuid.UUID, lease time.Duration) error {
	return s.q(pg.WithTenant(ctx, tenantID), func(q *sqlcgen.Queries) error {
		return q.ExtendCompanyCopyResyncLease(ctx, sqlcgen.ExtendCompanyCopyResyncLeaseParams{LeaseSeconds: seconds(lease), TenantID: tenantID})
	})
}

func (s *Store) RetireBefore(ctx context.Context, tenantID uuid.UUID, epoch int) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		if err := q.ArchiveClientCopiesBeforeEpoch(ctx, sqlcgen.ArchiveClientCopiesBeforeEpochParams{RestoreEpoch: int32(epoch), TenantID: tenantID}); err != nil {
			return err
		}
		if err := q.ArchiveVendorCopiesBeforeEpoch(ctx, sqlcgen.ArchiveVendorCopiesBeforeEpochParams{RestoreEpoch: int32(epoch), TenantID: tenantID}); err != nil {
			return err
		}
		return q.WithdrawLibraryCopiesBeforeEpoch(ctx, sqlcgen.WithdrawLibraryCopiesBeforeEpochParams{RestoreEpoch: int32(epoch), TenantID: tenantID})
	})
}

func (s *Store) CompleteResync(ctx context.Context, tenantID uuid.UUID, target int, claimedAt time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.CompleteCompanyCopyResync(ctx, sqlcgen.CompleteCompanyCopyResyncParams{
			TargetEpoch: int32(target), ClaimedAt: claimedAt, TenantID: tenantID,
		})
	})
}

func (s *Store) DeferResync(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var attempts int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		attempts, err = q.DeferCompanyCopyResync(ctx, tenantID)
		return err
	})
	return int(attempts), err
}

func date(t *time.Time) pgtype.Date {
	if t == nil {
		return pgtype.Date{}
	}
	return pgtype.Date{Time: *t, Valid: true}
}

func seconds(d time.Duration) int32 { return int32(d / time.Second) }

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
