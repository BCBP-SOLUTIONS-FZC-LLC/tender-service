// Package procurement is the PostgreSQL store of the Procurement module.
package procurement

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

// ordinalCheck is the check that holds a Tender to 250 Packages.
const ordinalCheck = "package_ordinal_check"

type Store struct {
	pool *pgcommon.Pool
}

var _ portproc.PackageStore = (*Store)(nil)

func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
	if errors.Is(err, pgcommon.ErrNoRows) {
		return procurement.ErrNotFound
	}
	return err
}

func (s *Store) List(ctx context.Context, tenantID, tenderID uuid.UUID, f portproc.PackageFilter) ([]procurement.Package, error) {
	p := sqlcgen.ListPackagesByTenderParams{TenantID: tenantID, TenderID: tenderID, PageSize: int32(f.Limit)} //nolint:gosec // limit is at most 101
	if f.State != nil {
		p.State = sqlcgen.NullPackageState{PackageState: sqlcgen.PackageState(*f.State), Valid: true}
	}
	if f.AfterOrdinal != nil {
		p.CursorOrdinal = pgtype.Int4{Int32: int32(*f.AfterOrdinal), Valid: true} //nolint:gosec // an ordinal is at most 250
	}
	var rows []sqlcgen.ListPackagesByTenderRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListPackagesByTender(ctx, p)
		return e
	})
	out := make([]procurement.Package, len(rows))
	for i, r := range rows {
		out[i] = view(tenantID, tenderID, sqlcgen.GetPackageViewRow(r))
	}
	return out, err
}

func (s *Store) Get(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error) {
	var row sqlcgen.GetPackageViewRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPackageView(ctx, sqlcgen.GetPackageViewParams{TenantID: tenantID, TenderID: tenderID, ID: packageID})
		return e
	})
	return view(tenantID, tenderID, row), err
}

func (s *Store) GetForUpdate(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error) {
	var row sqlcgen.Package
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPackageForUpdate(ctx, sqlcgen.GetPackageForUpdateParams{TenantID: tenantID, ID: packageID})
		return e
	})
	if err == nil && row.TenderID != tenderID {
		err = procurement.ErrNotFound
	}
	return packageRow(row), err
}

func (s *Store) Find(ctx context.Context, tenantID, packageID uuid.UUID) (procurement.Package, error) {
	var row sqlcgen.Package
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPackage(ctx, sqlcgen.GetPackageParams{TenantID: tenantID, ID: packageID})
		return e
	})
	return packageRow(row), err
}

func packageRow(row sqlcgen.Package) procurement.Package {
	return procurement.Package{
		ID: row.ID, TenantID: row.TenantID, TenderID: row.TenderID, Ordinal: int(row.Ordinal), Name: row.Name,
		OwningDepartmentID: row.OwningDepartmentID, State: procurement.PackageState(row.State), Round: int(row.Round),
		OfferDueAt: pg.FromTimestamp(row.OfferDueAt), SectionID: pg.FromUUID(row.SectionID), AbandonReason: pg.FromText(row.AbandonReason),
		RecordVersion: row.RecordVersion, UpdatedAt: row.UpdatedAt,
	}
}

func (s *Store) Close(ctx context.Context, tenantID, packageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.ClosePackage(ctx, sqlcgen.ClosePackageParams{TenantID: tenantID, ID: packageID})
		return e
	})
}

func (s *Store) MoveToEvaluation(ctx context.Context, tenantID, packageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.MovePackageToEvaluation(ctx, sqlcgen.MovePackageToEvaluationParams{TenantID: tenantID, ID: packageID})
		return e
	})
}

func (s *Store) MoveToSelected(ctx context.Context, tenantID, packageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.MovePackageToSelected(ctx, sqlcgen.MovePackageToSelectedParams{TenantID: tenantID, ID: packageID})
		return e
	})
}

func (s *Store) HasLiveStage(ctx context.Context, tenantID, packageID uuid.UUID, stageType string) (bool, error) {
	var live bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		live, e = q.PackageHasLiveStage(ctx, sqlcgen.PackageHasLiveStageParams{
			TenantID: tenantID, PackageID: pgtype.UUID{Bytes: packageID, Valid: true}, StageType: sqlcgen.StageType(stageType),
		})
		return e
	})
	return live, err
}

func (s *Store) ClaimCloses(ctx context.Context, batch int, lease time.Duration) ([]portproc.PackageRef, error) {
	var rows []sqlcgen.ClaimPackageClosesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimPackageCloses(ctx, sqlcgen.ClaimPackageClosesParams{
			Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // configured bounds
		})
		return e
	})
	out := make([]portproc.PackageRef, len(rows))
	for i, r := range rows {
		out[i] = portproc.PackageRef{TenantID: r.TenantID, PackageID: r.PackageID}
	}
	return out, err
}

func (s *Store) ClaimReminders(ctx context.Context, since, until time.Time, batch int, lease time.Duration) ([]portproc.PackageRef, error) {
	var rows []sqlcgen.ClaimPackageRemindersRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimPackageReminders(ctx, sqlcgen.ClaimPackageRemindersParams{
			Since: since, Until: until, Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // configured bounds
		})
		return e
	})
	out := make([]portproc.PackageRef, len(rows))
	for i, r := range rows {
		out[i] = portproc.PackageRef{TenantID: r.TenantID, PackageID: r.PackageID}
	}
	return out, err
}

func (s *Store) Insert(ctx context.Context, id, tenantID, tenderID uuid.UUID, in procurement.NewPackage) (procurement.Package, error) {
	var row sqlcgen.InsertPackageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertPackage(ctx, sqlcgen.InsertPackageParams{
			ID: id, TenantID: tenantID, TenderID: tenderID, Name: in.Name, OwningDepartmentID: in.OwningDepartmentID,
			OfferDueAt: pg.Timestamp(in.OfferDueAt), SectionID: pg.UUID(in.SectionID),
		})
		return e
	})
	switch {
	case pgcommon.IsCheckViolation(err) && pgcommon.ConstraintName(err) == ordinalCheck:
		return procurement.Package{}, procurement.ErrPackageLimit
	case pgcommon.IsUniqueViolation(err):
		return procurement.Package{}, procurement.ErrOrdinalTaken
	case err != nil:
		return procurement.Package{}, err
	}
	return procurement.Package{
		ID: row.ID, TenantID: tenantID, TenderID: tenderID, Ordinal: int(row.Ordinal), Name: in.Name,
		OwningDepartmentID: in.OwningDepartmentID, State: procurement.PackageState(row.State), Round: int(row.Round),
		OfferDueAt: in.OfferDueAt, SectionID: in.SectionID, RecordVersion: row.RecordVersion, UpdatedAt: row.CreatedAt,
	}, nil
}

func (s *Store) Update(ctx context.Context, tenantID, packageID uuid.UUID, version int64, p procurement.Patch) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UpdatePackage(ctx, sqlcgen.UpdatePackageParams{
			Name: pg.Text(p.Name), OfferDueAt: pg.Timestamp(p.OfferDueAt), SectionID: pg.UUID(p.SectionID),
			OwningDepartmentID: pg.UUID(p.OwningDepartmentID), TenantID: tenantID, ID: packageID, RecordVersion: version,
		})
		return e
	})
}

func (s *Store) SectionOfTender(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.SectionOfTender(ctx, sqlcgen.SectionOfTenderParams{TenantID: tenantID, TenderID: tenderID, ID: sectionID})
		return e
	})
	return ok, err
}

func (s *Store) ApprovedPackageListCandidates(ctx context.Context, tenantID, tenderID uuid.UUID) ([]portproc.PackageListDeliverable, error) {
	var rows []sqlcgen.ApprovedPackageListCandidatesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ApprovedPackageListCandidates(ctx, sqlcgen.ApprovedPackageListCandidatesParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := make([]portproc.PackageListDeliverable, len(rows))
	for i, r := range rows {
		out[i] = portproc.PackageListDeliverable{Key: r.DeliverableKey, ProfileVersion: r.ProfileVersion}
	}
	return out, err
}

func (s *Store) Abandon(ctx context.Context, tenantID, packageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.AbandonPackage(ctx, sqlcgen.AbandonPackageParams{TenantID: tenantID, ID: packageID})
		return e
	})
}

func (s *Store) AbandonOpenOnClose(ctx context.Context, tenantID, tenderID uuid.UUID) ([]procurement.Package, error) {
	var rows []sqlcgen.AbandonOpenPackagesOnCloseRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.AbandonOpenPackagesOnClose(ctx, sqlcgen.AbandonOpenPackagesOnCloseParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := make([]procurement.Package, len(rows))
	for i, r := range rows {
		out[i] = procurement.Package{
			ID: r.ID, TenantID: tenantID, TenderID: tenderID, Ordinal: int(r.Ordinal), Round: int(r.Round), State: procurement.PackageState(r.FromState),
		}
	}
	return out, err
}

func (s *Store) MoveToIssued(ctx context.Context, tenantID, packageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.MovePackageToIssued(ctx, sqlcgen.MovePackageToIssuedParams{TenantID: tenantID, ID: packageID})
		return e
	})
}

func (s *Store) Retender(ctx context.Context, tenantID, packageID uuid.UUID, offerDueAt *time.Time) (int, error) {
	var row sqlcgen.RetenderPackageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RetenderPackage(ctx, sqlcgen.RetenderPackageParams{OfferDueAt: pg.Timestamp(offerDueAt), TenantID: tenantID, ID: packageID})
		return e
	})
	return int(row.Round), err
}

func view(tenantID, tenderID uuid.UUID, r sqlcgen.GetPackageViewRow) procurement.Package {
	return procurement.Package{
		ID: r.ID, TenantID: tenantID, TenderID: tenderID, Ordinal: int(r.Ordinal), Name: r.Name, OwningDepartmentID: r.OwningDepartmentID,
		State: procurement.PackageState(r.State), Round: int(r.Round), OfferDueAt: pg.FromTimestamp(r.OfferDueAt),
		SectionID: pg.FromUUID(r.SectionID), AbandonReason: pg.FromText(r.AbandonReason), Invited: int(r.InvitedCount),
		Responded: int(r.RespondedCount), Outstanding: int(r.OutstandingCount), RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}
