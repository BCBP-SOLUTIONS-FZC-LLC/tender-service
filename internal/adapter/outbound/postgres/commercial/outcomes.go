package commercial

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.OutcomeStore = (*Store)(nil)

func (s *Store) Outcome(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.Outcome, error) {
	var row sqlcgen.TenderOutcome
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenderOutcome(ctx, sqlcgen.GetTenderOutcomeParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if err != nil {
		return commercial.Outcome{}, err
	}
	return outcome(row), nil
}

func outcome(row sqlcgen.TenderOutcome) commercial.Outcome {
	return commercial.Outcome{
		ID: row.ID, TenantID: row.TenantID, TenderID: row.TenderID, ChainSeq: row.ChainSeq, ClientID: pg.FromUUID(row.ClientID),
		Sector: pg.FromText(row.Sector), Region: pg.FromText(row.Region), FinalState: string(row.FinalState),
		SubmittedAt: pg.FromTimestamp(row.SubmittedAt), ClosedOn: *pg.FromDate(row.ClosedOn), ReasonCategory: pg.FromText(row.ReasonCategory),
		EstimatedValue: pg.FromNumeric(row.EstimatedValue), AwardedValue: pg.FromNumeric(row.AwardedValue), Currency: pg.FromText(row.Currency),
		BidCostHours: pg.FromNumeric(row.BidCostHours), BidCostAmount: pg.FromNumeric(row.BidCostAmount),
		BidCostCurrency: pg.FromText(row.BidCostCurrency), BidCostByCategory: row.BidCostByCategory, WithdrawnBy: pg.FromText(row.WithdrawnBy),
		Competitors: row.Competitors, Restricted: row.Restricted, RecordVersion: row.RecordVersion, OccurredAt: row.UpdatedAt,
	}
}

func (s *Store) InsertOutcome(ctx context.Context, o commercial.Outcome) error {
	p := sqlcgen.InsertTenderOutcomeParams{
		ID: o.ID, TenantID: o.TenantID, TenderID: o.TenderID, ClientID: pg.UUID(o.ClientID), Sector: pg.Text(o.Sector), Region: pg.Text(o.Region),
		FinalState: sqlcgen.TenderState(o.FinalState), SubmittedAt: pg.Timestamp(o.SubmittedAt), ReasonCategory: pg.Text(o.ReasonCategory),
		Currency: pg.Text(o.Currency), BidCostCurrency: pg.Text(o.BidCostCurrency), Competitors: o.Competitors, Restricted: o.Restricted, ChainSeq: o.ChainSeq,
		WithdrawnBy: pg.Text(o.WithdrawnBy),
	}
	var err error
	if p.ClosedOn, err = pg.Date(&o.ClosedOn); err != nil {
		return err
	}
	if p.EstimatedValue, err = pg.Numeric(o.EstimatedValue); err != nil {
		return err
	}
	if p.AwardedValue, err = pg.Numeric(o.AwardedValue); err != nil {
		return err
	}
	if p.BidCostHours, err = pg.Numeric(o.BidCostHours); err != nil {
		return err
	}
	if p.BidCostAmount, err = pg.Numeric(o.BidCostAmount); err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.InsertTenderOutcome(ctx, p)
		return e
	})
}

func (s *Store) FirstMainOfferSentAt(ctx context.Context, tenantID, tenderID uuid.UUID) (*time.Time, error) {
	var sent time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		sent, e = q.FirstMainOfferSentAt(ctx, sqlcgen.FirstMainOfferSentAtParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sent, nil
}

func (s *Store) TenderEstimate(ctx context.Context, tenantID, tenderID uuid.UUID) (value, currency *string, err error) {
	var row sqlcgen.GetTenderEstimateRow
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenderEstimate(ctx, sqlcgen.GetTenderEstimateParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return pg.FromNumeric(row.EstimatedValue), pg.FromText(row.EstimatedValueCurrency), err
}

func (s *Store) UpdateOutcomeState(ctx context.Context, tenantID, tenderID uuid.UUID, finalState string, withdrawnBy, closedOn *string, chainSeq int64) error {
	closed, err := pg.Date(closedOn)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UpdateTenderOutcomeState(ctx, sqlcgen.UpdateTenderOutcomeStateParams{
			TenantID: tenantID, TenderID: tenderID, FinalState: sqlcgen.TenderState(finalState), ClosedOn: closed, ChainSeq: chainSeq,
			WithdrawnBy: pg.Text(withdrawnBy),
		})
		return e
	})
}

func (s *Store) UpdateOutcomeAward(ctx context.Context, tenantID, tenderID uuid.UUID, a commercial.OutcomeAward, chainSeq int64) error {
	p := sqlcgen.UpdateTenderOutcomeAwardParams{
		TenantID: tenantID, TenderID: tenderID, Currency: pg.Text(a.Currency), ReasonCategory: pg.Text(a.ReasonCategory),
		Competitors: a.Competitors, ChainSeq: chainSeq,
	}
	var err error
	if p.AwardedValue, err = pg.Numeric(a.AwardedValue); err != nil {
		return err
	}
	if p.EstimatedValue, err = pg.Numeric(a.EstimatedValue); err != nil {
		return err
	}
	if p.ClosedOn, err = pg.Date(a.ClosedOn); err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UpdateTenderOutcomeAward(ctx, p)
		return e
	})
}

func (s *Store) SetOutcomeRestricted(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.SetTenderOutcomeRestricted(ctx, sqlcgen.SetTenderOutcomeRestrictedParams{TenantID: tenantID, TenderID: tenderID, ChainSeq: chainSeq})
		return e
	})
}
