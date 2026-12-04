package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.ComplianceStore = (*Store)(nil)

func (s *Store) List(ctx context.Context, tenantID, tenderID uuid.UUID, f portcomm.ComplianceFilter) ([]commercial.Item, error) {
	p := sqlcgen.ListComplianceItemsParams{TenantID: tenantID, TenderID: tenderID, IncludeWithdrawn: f.IncludeWithdrawn,
		PageSize: int32(f.Limit)} //nolint:gosec // a page size of 1 to 101
	if f.Statement != nil {
		p.Statement = sqlcgen.NullComplianceStatement{ComplianceStatement: sqlcgen.ComplianceStatement(*f.Statement), Valid: true}
	}
	if f.FromContractReview != nil {
		p.FromContractReview = pgtype.Bool{Bool: *f.FromContractReview, Valid: true}
	}
	if f.After != uuid.Nil {
		p.CursorID = pg.UUID(&f.After)
	}
	var out []commercial.Item
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListComplianceItems(ctx, p)
		for _, r := range rows {
			out = append(out, commercial.Item{
				ID: r.ID, TenantID: tenantID, TenderID: tenderID, FromContractReview: r.FromContractReview, FieldKey: pg.FromText(r.FieldKey),
				PackageID: pg.FromUUID(r.PackageID), Statement: commercial.Statement(r.Statement), PositionResult: pg.FromText(r.PositionResult),
				Handling: pg.FromText(r.Handling), SectionID: pg.FromUUID(r.SectionID), ClarificationItemID: pg.FromUUID(r.ClarificationItemID),
				RecordedBy: r.RecordedBySubjectID, WithdrawnAt: pg.FromTimestamp(r.WithdrawnAt), WithdrawnBy: pg.FromUUID(r.WithdrawnBySubjectID),
				Protected: r.Protected, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
			})
		}
		return err
	})
	return out, err
}

func (s *Store) Get(ctx context.Context, tenantID, tenderID, id uuid.UUID) (commercial.Item, error) {
	var row sqlcgen.ComplianceItem
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetComplianceItemOfTender(ctx, sqlcgen.GetComplianceItemOfTenderParams{TenantID: tenantID, TenderID: tenderID, ID: id})
		return e
	})
	return item(row), err
}

func (s *Store) GetForUpdate(ctx context.Context, tenantID, tenderID, id uuid.UUID) (commercial.Item, error) {
	var row sqlcgen.ComplianceItem
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetComplianceItemForUpdate(ctx, sqlcgen.GetComplianceItemForUpdateParams{TenantID: tenantID, TenderID: tenderID, ID: id})
		return e
	})
	return item(row), err
}

func (s *Store) References(ctx context.Context, tenantID, tenderID uuid.UUID, packageID, sectionID, clarificationID *uuid.UUID) (portcomm.References, error) {
	var out portcomm.References
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.CheckComplianceReferences(ctx, sqlcgen.CheckComplianceReferencesParams{TenantID: tenantID, TenderID: tenderID,
			PackageID: pg.UUID(packageID), SectionID: pg.UUID(sectionID), ClarificationItemID: pg.UUID(clarificationID)})
		out = portcomm.References{Package: row.PackageOk.Bool, Section: row.SectionOk.Bool, Clarification: row.ClarificationOk.Bool}
		return err
	})
	return out, err
}

func (s *Store) Insert(ctx context.Context, i commercial.Item) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.InsertComplianceItem(ctx, sqlcgen.InsertComplianceItemParams{
			ID: i.ID, TenantID: i.TenantID, TenderID: i.TenderID, FromContractReview: i.FromContractReview, FieldKey: pg.Text(i.FieldKey),
			PackageID: pg.UUID(i.PackageID), Statement: sqlcgen.ComplianceStatement(i.Statement), PositionResult: pg.Text(i.PositionResult),
			Handling: pg.Text(i.Handling), SectionID: pg.UUID(i.SectionID), ClarificationItemID: pg.UUID(i.ClarificationItemID),
			RecordedBySubjectID: i.RecordedBy, Protected: i.Protected,
		})
		return err
	})
}

func (s *Store) Update(ctx context.Context, tenantID, id uuid.UUID, recordVersion int64, p commercial.ItemPatch, protected *string) error {
	arg := sqlcgen.UpdateComplianceItemParams{
		TenantID: tenantID, ID: id, RecordVersion: recordVersion, Protected: pg.Text(protected),
		SetFieldKey: p.FieldKey.Set, FieldKey: pg.Text(p.FieldKey.Value),
		SetPackageID: p.PackageID.Set, PackageID: pg.UUID(p.PackageID.Value),
		SetPositionResult: p.PositionResult.Set, PositionResult: pg.Text(p.PositionResult.Value),
		SetHandling: p.Handling.Set, Handling: pg.Text(p.Handling.Value),
		SetSectionID: p.SectionID.Set, SectionID: pg.UUID(p.SectionID.Value),
		SetClarificationItemID: p.ClarificationItemID.Set, ClarificationItemID: pg.UUID(p.ClarificationItemID.Value),
	}
	if p.Statement != nil {
		arg.Statement = sqlcgen.NullComplianceStatement{ComplianceStatement: sqlcgen.ComplianceStatement(*p.Statement), Valid: true}
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.UpdateComplianceItem(ctx, arg)
		return err
	})
}

func (s *Store) Withdraw(ctx context.Context, tenantID, id uuid.UUID, recordVersion int64, by uuid.UUID, at time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.WithdrawComplianceItem(ctx, sqlcgen.WithdrawComplianceItemParams{TenantID: tenantID, ID: id, RecordVersion: recordVersion,
			WithdrawnAt: pg.Timestamp(&at), WithdrawnBySubjectID: pg.UUID(&by)})
		return err
	})
}

func (s *Store) Restore(ctx context.Context, tenantID, id uuid.UUID, recordVersion int64) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.RestoreComplianceItem(ctx, sqlcgen.RestoreComplianceItemParams{TenantID: tenantID, ID: id, RecordVersion: recordVersion})
		return err
	})
}

func item(r sqlcgen.ComplianceItem) commercial.Item {
	return commercial.Item{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, FromContractReview: r.FromContractReview, FieldKey: pg.FromText(r.FieldKey),
		PackageID: pg.FromUUID(r.PackageID), Statement: commercial.Statement(r.Statement), PositionResult: pg.FromText(r.PositionResult),
		Handling: pg.FromText(r.Handling), SectionID: pg.FromUUID(r.SectionID), ClarificationItemID: pg.FromUUID(r.ClarificationItemID),
		RecordedBy: r.RecordedBySubjectID, WithdrawnAt: pg.FromTimestamp(r.WithdrawnAt), WithdrawnBy: pg.FromUUID(r.WithdrawnBySubjectID),
		Protected: r.Protected, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}
