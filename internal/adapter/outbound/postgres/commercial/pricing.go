package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.PricingStore = (*Store)(nil)

func (s *Store) ListHandoffs(ctx context.Context, tenantID, tenderID uuid.UUID, after *portcomm.HandoffCursor, limit int) ([]commercial.Handoff, error) {
	p := sqlcgen.ListPricingHandoffsParams{TenantID: tenantID, TenderID: tenderID, PageSize: int32(limit)} //nolint:gosec // a page is at most 101
	if after != nil {
		p.CursorSentAt, p.CursorID = pg.Timestamp(&after.SentAt), pg.UUID(&after.ID)
	}
	var rows []sqlcgen.PricingHandoff
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListPricingHandoffs(ctx, p)
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]commercial.Handoff, len(rows))
	for i, r := range rows {
		if out[i], err = handoff(r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) GetHandoff(ctx context.Context, tenantID, id uuid.UUID) (commercial.Handoff, error) {
	return s.oneHandoff(ctx, func(q *sqlcgen.Queries) (sqlcgen.PricingHandoff, error) {
		return q.GetPricingHandoff(ctx, sqlcgen.GetPricingHandoffParams{TenantID: tenantID, ID: id})
	})
}

func (s *Store) LockHandoff(ctx context.Context, tenantID, id uuid.UUID) (commercial.Handoff, error) {
	return s.oneHandoff(ctx, func(q *sqlcgen.Queries) (sqlcgen.PricingHandoff, error) {
		return q.GetPricingHandoffForUpdate(ctx, sqlcgen.GetPricingHandoffForUpdateParams{TenantID: tenantID, ID: id})
	})
}

func (s *Store) LatestReturnedHandoff(ctx context.Context, tenantID, tenderID uuid.UUID) (*commercial.Handoff, error) {
	h, err := s.oneHandoff(ctx, func(q *sqlcgen.Queries) (sqlcgen.PricingHandoff, error) {
		return q.GetLatestReturnedPricingHandoff(ctx, sqlcgen.GetLatestReturnedPricingHandoffParams{TenantID: tenantID, TenderID: tenderID})
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func (s *Store) oneHandoff(ctx context.Context, read func(*sqlcgen.Queries) (sqlcgen.PricingHandoff, error)) (commercial.Handoff, error) {
	var row sqlcgen.PricingHandoff
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = read(q)
		return e
	})
	if err != nil {
		return commercial.Handoff{}, err
	}
	return handoff(row)
}

func (s *Store) InsertHandoff(ctx context.Context, h commercial.Handoff) error {
	prices, err := json.Marshal(h.VendorPrices)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.InsertPricingHandoff(ctx, sqlcgen.InsertPricingHandoffParams{
			ID: h.ID, TenantID: h.TenantID, TenderID: h.TenderID, SentAt: h.SentAt, SentBySubjectID: h.SentByID, KtiVersionID: h.KTIVersionID,
			VendorPrices: prices, BundleObjectKey: h.BundleObjectKey, BundleHash: h.BundleHash,
			BundleSizeBytes: h.BundleSizeBytes, BundleVersionIds: pg.UUIDs(h.BundleVersionIDs),
		})
		return e
	})
}

func (s *Store) ReturnHandoff(ctx context.Context, tenantID, id uuid.UUID, version int64, at time.Time, r commercial.PricedResult) error {
	direct, err := pg.Numeric(&r.DirectCost)
	if err != nil {
		return err
	}
	indirect, err := pg.Numeric(&r.IndirectCost)
	if err != nil {
		return err
	}
	risk, err := pg.Numeric(&r.RiskCost)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.ReturnPricingHandoff(ctx, sqlcgen.ReturnPricingHandoffParams{
			ReturnedAt: pg.Timestamp(&at), PricedDeliverableID: pg.UUID(&r.DeliverableID), DirectCost: direct, IndirectCost: indirect,
			RiskCost: risk, Currency: pg.Text(&r.Currency), TenantID: tenantID, ID: id, RecordVersion: version,
		})
		return e
	})
}

func (s *Store) IsNativeFileDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (bool, error) {
	var native bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		native, e = q.GetDeliverableNativeFile(ctx, sqlcgen.GetDeliverableNativeFileParams{TenantID: tenantID, TenderID: tenderID, ID: deliverableID})
		return e
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return false, nil
	}
	return native, err
}

func (s *Store) SelectedVendorPrices(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.VendorPrice, error) {
	var rows []sqlcgen.ListSelectedVendorPricesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSelectedVendorPrices(ctx, sqlcgen.ListSelectedVendorPricesParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := make([]commercial.VendorPrice, len(rows))
	for i, r := range rows {
		out[i] = commercial.VendorPrice{PackageID: r.PackageID, Amount: pg.FromNumeric(r.OfferAmount), Currency: pg.FromText(r.OfferCurrency)}
	}
	return out, err
}

func (s *Store) ReadPricingFlags(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.PricingFlags, error) {
	var flags commercial.PricingFlags
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		latest, e := q.GetLatestPricingHandoff(ctx, sqlcgen.GetLatestPricingHandoffParams{TenantID: tenantID, TenderID: tenderID})
		switch {
		case errors.Is(e, pgcommon.ErrNoRows):
		case e != nil:
			return e
		default:
			flags.HasHandoff, flags.LatestHandoffID = true, &latest.ID
		}
		rows, e := q.ListPricingStaleness(ctx, sqlcgen.ListPricingStalenessParams{TenantID: tenantID, TenderID: tenderID})
		if e != nil {
			return e
		}
		for _, r := range rows {
			flags.Differing = append(flags.Differing, commercial.StalePrice{
				PackageID: r.PackageID, PriceSent: pg.FromNumeric(r.PriceSent), CurrencySent: pg.FromText(r.CurrencySent),
				PriceSelected: pg.FromNumeric(r.PriceSelected), CurrencySelected: pg.FromText(r.CurrencySelected),
			})
		}
		changed, e := q.GetLatestPriceChangeAt(ctx, sqlcgen.GetLatestPriceChangeAtParams{TenantID: tenantID, TenderID: tenderID})
		switch {
		case errors.Is(e, pgcommon.ErrNoRows):
			return nil
		case e != nil:
			return e
		}
		flags.LatestChange = &changed
		return nil
	})
	return flags, err
}

func (s *Store) CurrentPriceDecision(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, *time.Time, error) {
	var id *uuid.UUID
	var sealed *time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, e := q.GetCurrentRoundPriceDecision(ctx, sqlcgen.GetCurrentRoundPriceDecisionParams{TenantID: tenantID, TenderID: tenderID})
		if errors.Is(e, pgcommon.ErrNoRows) {
			return nil
		}
		if e == nil {
			id, sealed = &row.ID, pg.FromTimestamp(row.SealedAt)
		}
		return e
	})
	return id, sealed, err
}

// handoff reads a row; an amount the row holds is read back as text.
func handoff(r sqlcgen.PricingHandoff) (commercial.Handoff, error) {
	var prices []commercial.VendorPrice
	if err := json.Unmarshal(r.VendorPrices, &prices); err != nil {
		return commercial.Handoff{}, err
	}
	if prices == nil {
		prices = []commercial.VendorPrice{}
	}
	return commercial.Handoff{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, SentAt: r.SentAt, SentByID: r.SentBySubjectID, KTIVersionID: r.KtiVersionID,
		VendorPrices: prices, BundleObjectKey: r.BundleObjectKey, BundleHash: r.BundleHash, ReturnedAt: pg.FromTimestamp(r.ReturnedAt),
		BundleSizeBytes: r.BundleSizeBytes, BundleVersionIDs: r.BundleVersionIds,
		PricedDeliverableID: pg.FromUUID(r.PricedDeliverableID), DirectCost: pg.FromNumeric(r.DirectCost),
		IndirectCost: pg.FromNumeric(r.IndirectCost), RiskCost: pg.FromNumeric(r.RiskCost), Currency: pg.FromText(r.Currency),
		RecordVersion: r.RecordVersion,
	}, nil
}
