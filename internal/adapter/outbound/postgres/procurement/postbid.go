package procurement

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

// PostBidStore is the PostgreSQL store of the post-bid register.
type PostBidStore struct {
	pool *pgcommon.Pool
}

var _ portproc.PostBidStore = (*PostBidStore)(nil)

func NewPostBidStore(pool *pgcommon.Pool) *PostBidStore { return &PostBidStore{pool: pool} }

func (s *PostBidStore) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
	if errors.Is(err, pgcommon.ErrNoRows) {
		return procurement.ErrNotFound
	}
	return err
}

func (s *PostBidStore) List(ctx context.Context, tenantID, tenderID uuid.UUID, f portproc.PostBidFilter) ([]procurement.PostBidItem, error) {
	p := sqlcgen.ListPostBidItemsParams{TenantID: tenantID, TenderID: tenderID, SubmissionID: pg.UUID(f.SubmissionID),
		PageSize: int32(f.Limit)} //nolint:gosec // limit is at most 101
	if f.Kind != nil {
		p.Kind = sqlcgen.NullPostBidKind{PostBidKind: sqlcgen.PostBidKind(*f.Kind), Valid: true}
	}
	if f.AfterAt != nil && f.AfterID != nil {
		p.CursorRecordedAt = pg.Timestamp(f.AfterAt)
		p.CursorID = pg.UUID(f.AfterID)
	}
	var rows []sqlcgen.ListPostBidItemsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListPostBidItems(ctx, p)
		return e
	})
	out := make([]procurement.PostBidItem, len(rows))
	for i, r := range rows {
		out[i] = procurement.PostBidItem{
			ID: r.ID, TenantID: tenantID, TenderID: tenderID, Kind: procurement.PostBidKind(r.Kind), ParentItemID: pg.FromUUID(r.ParentItemID),
			SubmissionID: pg.FromUUID(r.SubmissionID), OccurredOn: pg.FromDate(r.OccurredOn), RecordedBy: r.RecordedBySubjectID,
			RecordedAt: r.RecordedAt, Protected: r.Protected, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
		}
	}
	return out, err
}

func (s *PostBidStore) Get(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (procurement.PostBidItem, error) {
	var row sqlcgen.PostBidItem
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPostBidItem(ctx, sqlcgen.GetPostBidItemParams{TenantID: tenantID, ID: itemID})
		return e
	})
	if err == nil && row.TenderID != tenderID {
		err = procurement.ErrNotFound
	}
	if err != nil {
		return procurement.PostBidItem{}, err
	}
	return procurement.PostBidItem{
		ID: row.ID, TenantID: row.TenantID, TenderID: row.TenderID, Kind: procurement.PostBidKind(row.Kind), ParentItemID: pg.FromUUID(row.ParentItemID),
		SubmissionID: pg.FromUUID(row.SubmissionID), OccurredOn: pg.FromDate(row.OccurredOn), RecordedBy: row.RecordedBySubjectID,
		RecordedAt: row.RecordedAt, Protected: row.Protected, RecordVersion: row.RecordVersion, UpdatedAt: row.UpdatedAt,
	}, nil
}

func (s *PostBidStore) Insert(ctx context.Context, it procurement.PostBidItem) error {
	on, err := pg.Date(it.OccurredOn)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.InsertPostBidItem(ctx, sqlcgen.InsertPostBidItemParams{
			ID: it.ID, TenantID: it.TenantID, TenderID: it.TenderID, Kind: sqlcgen.PostBidKind(it.Kind), ParentItemID: pg.UUID(it.ParentItemID),
			SubmissionID: pg.UUID(it.SubmissionID), OccurredOn: on, RecordedBySubjectID: it.RecordedBy, RecordedAt: it.RecordedAt, Protected: it.Protected,
		})
		return e
	})
}

func (s *PostBidStore) Update(ctx context.Context, tenantID, itemID uuid.UUID, version int64, ch portproc.PostBidChange) error {
	on, err := pg.Date(ch.OccurredOn)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UpdatePostBidItem(ctx, sqlcgen.UpdatePostBidItemParams{
			ParentItemID: pg.UUID(ch.ParentItemID), SubmissionID: pg.UUID(ch.SubmissionID), OccurredOn: on, Protected: pg.Text(ch.Protected),
			TenantID: tenantID, ID: itemID, RecordVersion: version,
		})
		return e
	})
}

func (s *PostBidStore) HasCurrentMainOffer(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	return s.exists(ctx, func(q *sqlcgen.Queries) (bool, error) {
		return q.PostBidHasCurrentMainOffer(ctx, sqlcgen.PostBidHasCurrentMainOfferParams{TenantID: tenantID, TenderID: tenderID})
	})
}

func (s *PostBidStore) CurrentOffer(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error) {
	return s.exists(ctx, func(q *sqlcgen.Queries) (bool, error) {
		return q.PostBidIsCurrentOffer(ctx, sqlcgen.PostBidIsCurrentOfferParams{TenantID: tenantID, TenderID: tenderID, ID: submissionID})
	})
}

func (s *PostBidStore) SubmissionOfTender(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error) {
	return s.exists(ctx, func(q *sqlcgen.Queries) (bool, error) {
		return q.PostBidIsSubmissionOfTender(ctx, sqlcgen.PostBidIsSubmissionOfTenderParams{TenantID: tenantID, TenderID: tenderID, ID: submissionID})
	})
}

func (s *PostBidStore) exists(ctx context.Context, fn func(*sqlcgen.Queries) (bool, error)) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = fn(q)
		return e
	})
	return ok, err
}
