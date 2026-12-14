package commercial

import (
	"bytes"
	"context"
	"slices"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.SecurityStore = (*Store)(nil)

func (s *Store) ListSecurities(ctx context.Context, tenantID, tenderID uuid.UUID, f portcomm.SecurityFilter) ([]commercial.Security, error) {
	p := sqlcgen.ListSecuritiesByTenderParams{TenantID: tenantID, TenderID: tenderID, PageSize: int32(f.Limit)} //nolint:gosec // a page is at most 101
	if f.Kind != nil {
		p.Kind = sqlcgen.NullSecurityKind{SecurityKind: sqlcgen.SecurityKind(*f.Kind), Valid: true}
	}
	if f.Status != nil {
		p.Status = sqlcgen.NullSecurityStatus{SecurityStatus: sqlcgen.SecurityStatus(*f.Status), Valid: true}
	}
	if f.After != uuid.Nil {
		p.CursorID = pg.UUID(&f.After)
	}
	var rows []sqlcgen.ListSecuritiesByTenderRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSecuritiesByTender(ctx, p)
		return e
	})
	out := make([]commercial.Security, len(rows))
	for i, r := range rows {
		out[i] = commercial.Security{
			ID: r.ID, TenantID: tenantID, TenderID: tenderID, Kind: commercial.SecurityKind(r.Kind), Status: commercial.SecurityStatus(r.Status),
			Amount: pg.FromNumeric(r.Amount), Currency: pg.FromText(r.Currency), Beneficiary: pg.FromText(r.Beneficiary),
			Issuer: pg.FromText(r.Issuer), RequiredForm: pg.FromText(r.RequiredForm), ValidUntil: pg.FromDate(r.ValidUntil),
			RequiredUntil: pg.FromDate(r.RequiredUntil), DueOn: pg.FromDate(r.DueOn), ReturnableKey: pg.FromText(r.ReturnableKey),
			DocumentVersionID: pg.FromUUID(r.DocumentVersionID), ReleaseDue: r.ReleaseDue, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
		}
	}
	return out, err
}

func (s *Store) GetSecurity(ctx context.Context, tenantID, id uuid.UUID) (commercial.Security, error) {
	var row sqlcgen.SecurityRecord
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSecurity(ctx, sqlcgen.GetSecurityParams{TenantID: tenantID, ID: id})
		return e
	})
	return security(row), err
}

func (s *Store) LockSecurity(ctx context.Context, tenantID, id uuid.UUID) (commercial.Security, error) {
	var row sqlcgen.SecurityRecord
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSecurityForUpdate(ctx, sqlcgen.GetSecurityForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return security(row), err
}

func (s *Store) InsertSecurity(ctx context.Context, rec commercial.Security) error {
	p, err := securityDetails(rec)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.InsertSecurityRecord(ctx, sqlcgen.InsertSecurityRecordParams{
			ID: rec.ID, TenantID: rec.TenantID, TenderID: rec.TenderID, Kind: sqlcgen.SecurityKind(rec.Kind), Amount: p.Amount,
			Currency: p.Currency, Beneficiary: p.Beneficiary, Issuer: p.Issuer, RequiredForm: p.RequiredForm, RequiredUntil: p.RequiredUntil,
			DueOn: p.DueOn, ReturnableKey: p.ReturnableKey,
		})
		return e
	})
}

func (s *Store) UpdateSecurityDetails(ctx context.Context, tenantID uuid.UUID, version int64, rec commercial.Security) error {
	p, err := securityDetails(rec)
	if err != nil {
		return err
	}
	p.TenantID, p.ID, p.RecordVersion = tenantID, rec.ID, version
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UpdateSecurityDetails(ctx, p)
		return e
	})
}

func (s *Store) SetSecurityStatus(ctx context.Context, tenantID, id uuid.UUID, version int64, to commercial.SecurityStatus,
	documentID *uuid.UUID, validUntil *string,
) error {
	valid, err := pg.Date(validUntil)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SetSecurityStatus(ctx, sqlcgen.SetSecurityStatusParams{
			Status: sqlcgen.SecurityStatus(to), DocumentVersionID: pg.UUID(documentID), ValidUntil: valid, TenantID: tenantID, ID: id,
			RecordVersion: version,
		})
		return e
	})
}

func (s *Store) SecurityCoverage(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.CoverageItem, error) {
	var rows []sqlcgen.ListSecurityCoverageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSecurityCoverage(ctx, sqlcgen.ListSecurityCoverageParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := make([]commercial.CoverageItem, len(rows))
	for i, r := range rows {
		out[i] = commercial.CoverageItem{
			SecurityID: r.ID, Kind: commercial.SecurityKind(r.Kind), Status: commercial.SecurityStatus(r.Status),
			ValidUntil: pg.FromDate(r.ValidUntil), MustCoverUntil: pg.FromDate(r.MustCoverUntil),
			// A Tender that names no date to cover leaves nothing uncovered.
			Covers: !r.Covers.Valid || r.Covers.Bool, DaysRemaining: int(r.DaysRemaining),
		}
	}
	return out, err
}

func (s *Store) RequestBidBondExtensions(ctx context.Context, tenantID, tenderID uuid.UUID, offerValidUntil string) ([]commercial.BondMove, error) {
	date, err := pg.Date(&offerValidUntil)
	if err != nil {
		return nil, err
	}
	var rows []sqlcgen.RequestExtensionOnBidSecuritiesRow
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.RequestExtensionOnBidSecurities(ctx, sqlcgen.RequestExtensionOnBidSecuritiesParams{
			TenantID: tenantID, TenderID: tenderID, NewValidUntil: date,
		})
		return e
	})
	out := make([]commercial.BondMove, len(rows))
	for i, r := range rows {
		out[i] = commercial.BondMove{ID: r.ID, From: commercial.SecurityStatus(r.FromStatus)}
	}
	slices.SortFunc(out, func(a, b commercial.BondMove) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	return out, err
}

func (s *Store) MarkBidBondsReleaseDue(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.MarkBidBondsReleaseDue(ctx, sqlcgen.MarkBidBondsReleaseDueParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
}

func (s *Store) CancelRequestedOnClose(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.Security, error) {
	var rows []sqlcgen.CancelRequestedSecuritiesOnCloseRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.CancelRequestedSecuritiesOnClose(ctx, sqlcgen.CancelRequestedSecuritiesOnCloseParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := make([]commercial.Security, len(rows))
	for i, r := range rows {
		out[i] = commercial.Security{ID: r.ID, TenantID: tenantID, TenderID: tenderID, Kind: commercial.SecurityKind(r.Kind)}
	}
	return out, err
}

func securityDetails(rec commercial.Security) (sqlcgen.UpdateSecurityDetailsParams, error) {
	var p sqlcgen.UpdateSecurityDetailsParams
	var err error
	if p.Amount, err = pg.Numeric(rec.Amount); err != nil {
		return p, err
	}
	if p.RequiredUntil, err = pg.Date(rec.RequiredUntil); err != nil {
		return p, err
	}
	if p.DueOn, err = pg.Date(rec.DueOn); err != nil {
		return p, err
	}
	p.Currency, p.Beneficiary, p.Issuer = pg.Text(rec.Currency), pg.Text(rec.Beneficiary), pg.Text(rec.Issuer)
	p.RequiredForm, p.ReturnableKey = pg.Text(rec.RequiredForm), pg.Text(rec.ReturnableKey)
	return p, nil
}

func security(r sqlcgen.SecurityRecord) commercial.Security {
	return commercial.Security{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: commercial.SecurityKind(r.Kind), Status: commercial.SecurityStatus(r.Status),
		Amount: pg.FromNumeric(r.Amount), Currency: pg.FromText(r.Currency), Beneficiary: pg.FromText(r.Beneficiary), Issuer: pg.FromText(r.Issuer),
		RequiredForm: pg.FromText(r.RequiredForm), ValidUntil: pg.FromDate(r.ValidUntil), RequiredUntil: pg.FromDate(r.RequiredUntil),
		DueOn: pg.FromDate(r.DueOn), ReturnableKey: pg.FromText(r.ReturnableKey), DocumentVersionID: pg.FromUUID(r.DocumentVersionID),
		ReleaseDue: r.ReleaseDue, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}
