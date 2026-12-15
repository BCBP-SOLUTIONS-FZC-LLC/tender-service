package commercial

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.InvitationStore = (*Store)(nil)

func (s *Store) ListInvitations(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, f portcomm.InvitationFilter) ([]commercial.Invitation, error) {
	p := sqlcgen.ListInvitationsByPackageParams{
		TenderID: tenderID, TenantID: tenantID, PackageID: packageID, Round: int32(f.Round), PageSize: int32(f.Limit), //nolint:gosec // a round and a page are small
	}
	if f.Status != nil {
		p.Status = sqlcgen.NullInvitationStatus{InvitationStatus: sqlcgen.InvitationStatus(*f.Status), Valid: true}
	}
	if f.After != uuid.Nil {
		p.CursorID = pg.UUID(&f.After)
	}
	var rows []sqlcgen.ListInvitationsByPackageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListInvitationsByPackage(ctx, p)
		return e
	})
	out := make([]commercial.Invitation, len(rows))
	for i, r := range rows {
		out[i] = invitationView(tenantID, sqlcgen.GetInvitationViewRow(r))
	}
	return out, err
}

func (s *Store) GetInvitation(ctx context.Context, tenantID, tenderID, packageID, id uuid.UUID) (commercial.Invitation, error) {
	var row sqlcgen.GetInvitationViewRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetInvitationView(ctx, sqlcgen.GetInvitationViewParams{TenderID: tenderID, TenantID: tenantID, PackageID: packageID, ID: id})
		return e
	})
	return invitationView(tenantID, row), err
}

func (s *Store) LockInvitation(ctx context.Context, tenantID, id uuid.UUID) (commercial.Invitation, error) {
	var r sqlcgen.Invitation
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetInvitationForUpdate(ctx, sqlcgen.GetInvitationForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return commercial.Invitation{
		ID: r.ID, TenantID: r.TenantID, PackageID: r.PackageID, VendorID: r.VendorID, Round: int(r.Round),
		Status: commercial.InvitationStatus(r.Status), WithdrawnReason: pg.FromText(r.WithdrawnReason),
		IssuedSubmissionID: pg.FromUUID(r.IssuedSubmissionID), OfferAmount: pg.FromNumeric(r.OfferAmount),
		OfferCurrency: pg.FromText(r.OfferCurrency), SelectedAt: pg.FromTimestamp(r.SelectedAt), RecordVersion: r.RecordVersion,
		UpdatedAt: r.UpdatedAt,
	}, err
}

func (s *Store) InsertInvitation(ctx context.Context, id, tenantID, packageID, vendorID uuid.UUID, round int) error {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.InsertInvitation(ctx, sqlcgen.InsertInvitationParams{
			ID: id, TenantID: tenantID, PackageID: packageID, VendorID: vendorID, Round: int32(round), //nolint:gosec // a round is small
		})
		return e
	})
	if pgcommon.IsUniqueViolation(err) {
		return commercial.ErrDuplicateInvitation
	}
	return err
}

func (s *Store) DeleteInvitation(ctx context.Context, tenantID, id uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.DeleteInvitationBeforeIssue(ctx, sqlcgen.DeleteInvitationBeforeIssueParams{TenantID: tenantID, ID: id})
		return e
	})
}

func (s *Store) SetInvitationStatus(ctx context.Context, tenantID, id uuid.UUID, version int64, status commercial.InvitationStatus, reason *string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SetInvitationStatus(ctx, sqlcgen.SetInvitationStatusParams{
			Status: sqlcgen.InvitationStatus(status), WithdrawnReason: pg.Text(reason), TenantID: tenantID, ID: id, RecordVersion: version,
		})
		return e
	})
}

func (s *Store) SetInvitationOffer(ctx context.Context, tenantID, id uuid.UUID, version int64, amount, currency string) error {
	n, err := pg.Numeric(&amount)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SetInvitationOffer(ctx, sqlcgen.SetInvitationOfferParams{
			OfferAmount: n, OfferCurrency: pg.Text(&currency), TenantID: tenantID, ID: id, RecordVersion: version,
		})
		return e
	})
}

func (s *Store) WithdrawOpenInvitations(ctx context.Context, tenantID uuid.UUID, packageIDs []uuid.UUID) ([]commercial.Invitation, error) {
	ids := make([]string, len(packageIDs))
	for i, id := range packageIDs {
		ids[i] = id.String()
	}
	var rows []sqlcgen.WithdrawOpenInvitationsOnAbandonRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.WithdrawOpenInvitationsOnAbandon(ctx, sqlcgen.WithdrawOpenInvitationsOnAbandonParams{TenantID: tenantID, PackageIds: ids})
		return e
	})
	out := make([]commercial.Invitation, len(rows))
	for i, r := range rows {
		out[i] = commercial.Invitation{ID: r.ID, TenantID: tenantID, PackageID: r.PackageID, VendorID: r.VendorID, Round: int(r.Round)}
	}
	return out, err
}

func (s *Store) SetInvitationsIssued(ctx context.Context, tenantID, packageID uuid.UUID, round int, ids []uuid.UUID, submissionID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SetInvitationsIssued(ctx, sqlcgen.SetInvitationsIssuedParams{
			IssuedSubmissionID: pg.UUID(&submissionID), TenantID: tenantID, PackageID: packageID,
			Round: int32(round), InvitationIds: pg.UUIDs(ids), //nolint:gosec // a round is small
		})
		return e
	})
}

func (s *Store) WithdrawSelectedInvitation(ctx context.Context, tenantID, packageID uuid.UUID, round int, reason string) (commercial.Invitation, error) {
	var r sqlcgen.WithdrawSelectedInvitationRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.WithdrawSelectedInvitation(ctx, sqlcgen.WithdrawSelectedInvitationParams{
			WithdrawnReason: pg.Text(&reason), TenantID: tenantID, PackageID: packageID, Round: int32(round), //nolint:gosec // a round is small
		})
		return e
	})
	return commercial.Invitation{ID: r.ID, TenantID: tenantID, PackageID: packageID, VendorID: r.VendorID, Round: round}, err
}

func (s *Store) SelectInvitation(ctx context.Context, tenantID, packageID uuid.UUID, round int, id uuid.UUID, at time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SelectInvitation(ctx, sqlcgen.SelectInvitationParams{
			SelectedAt: pg.Timestamp(&at), TenantID: tenantID, ID: id, PackageID: packageID,
			Round: int32(round), //nolint:gosec // a round is small
		})
		return e
	})
}

func (s *Store) SetRoundNoResponse(ctx context.Context, tenantID, packageID uuid.UUID, round int) ([]commercial.Invitation, error) {
	var rows []sqlcgen.SetRoundNoResponseRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.SetRoundNoResponse(ctx, sqlcgen.SetRoundNoResponseParams{TenantID: tenantID, PackageID: packageID, Round: int32(round)}) //nolint:gosec // a round is small
		return e
	})
	out := make([]commercial.Invitation, len(rows))
	for i, r := range rows {
		out[i] = commercial.Invitation{
			ID: r.ID, TenantID: tenantID, PackageID: r.PackageID, VendorID: r.VendorID, Round: int(r.Round), Status: commercial.InvitationStatus(r.FromStatus),
		}
	}
	return out, err
}

func (s *Store) CountRoundOffers(ctx context.Context, tenantID, packageID uuid.UUID, round int) (int, error) {
	var n int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountRoundOffers(ctx, sqlcgen.CountRoundOffersParams{TenantID: tenantID, PackageID: packageID, Round: int32(round)}) //nolint:gosec // a round is small
		return e
	})
	return int(n), err
}

func (s *Store) MarkOfferArrived(ctx context.Context, tenantID, packageID, vendorID uuid.UUID, at time.Time) (
	commercial.Invitation, commercial.InvitationStatus, error,
) {
	var r sqlcgen.MarkInvitationOfferArrivedRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.MarkInvitationOfferArrived(ctx, sqlcgen.MarkInvitationOfferArrivedParams{ArrivedAt: at, TenantID: tenantID, PackageID: packageID, VendorID: vendorID})
		return e
	})
	inv := commercial.Invitation{
		ID: r.ID, TenantID: tenantID, PackageID: r.PackageID, VendorID: r.VendorID, Round: int(r.Round), Status: commercial.InvitationStatus(r.Status),
	}
	return inv, commercial.InvitationStatus(r.FromStatus), err
}

func (s *Store) Vendor(ctx context.Context, tenantID, vendorID uuid.UUID) (commercial.Vendor, error) {
	var r sqlcgen.GetVendorCopyRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetVendorCopy(ctx, sqlcgen.GetVendorCopyParams{TenantID: tenantID, ID: vendorID})
		return e
	})
	return commercial.Vendor{ID: r.ID, Name: r.Name, Archived: r.ArchivedAt.Valid}, err
}

func (s *Store) VendorHistory(ctx context.Context, tenantID, vendorID uuid.UUID, after *uuid.UUID, limit int) ([]commercial.HistoryItem, error) {
	var rows []sqlcgen.ListVendorInvitationHistoryRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListVendorInvitationHistory(ctx, sqlcgen.ListVendorInvitationHistoryParams{
			TenantID: tenantID, VendorID: vendorID, CursorID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // a page is at most 51
		})
		return e
	})
	out := make([]commercial.HistoryItem, len(rows))
	for i, r := range rows {
		out[i] = commercial.HistoryItem{
			InvitationID: r.InvitationID, TenderID: r.TenderID, TenderTitle: r.TenderTitle, TenderRestricted: r.TenderRestricted,
			PackageID: r.PackageID, PackageName: r.PackageName, Round: int(r.Round), Status: commercial.InvitationStatus(r.Status),
			OfferAmount: pg.FromNumeric(r.OfferAmount), OfferCurrency: pg.FromText(r.OfferCurrency), SelectedAt: pg.FromTimestamp(r.SelectedAt),
		}
	}
	return out, err
}

func invitationView(tenantID uuid.UUID, r sqlcgen.GetInvitationViewRow) commercial.Invitation {
	inv := commercial.Invitation{
		ID: r.ID, TenantID: tenantID, PackageID: r.PackageID, VendorID: r.VendorID, VendorName: r.VendorName,
		VendorArchived: r.VendorArchivedAt.Valid, VendorPrequalifiedUntil: pg.FromDate(r.PrequalifiedUntil), Round: int(r.Round),
		Status: commercial.InvitationStatus(r.Status), WithdrawnReason: pg.FromText(r.WithdrawnReason),
		IssuedSubmissionID: pg.FromUUID(r.IssuedSubmissionID), OfferAmount: pg.FromNumeric(r.OfferAmount),
		OfferCurrency: pg.FromText(r.OfferCurrency), SelectedAt: pg.FromTimestamp(r.SelectedAt), RecordVersion: r.RecordVersion,
		UpdatedAt: r.UpdatedAt,
	}
	if s, ok := r.ClientApproval.(string); ok {
		inv.ClientApproval = &s
	}
	return inv
}
