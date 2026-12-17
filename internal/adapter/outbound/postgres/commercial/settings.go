package commercial

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.SettingsStore = (*Store)(nil)

func (s *Store) Ensure(ctx context.Context, tenantID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error { return q.EnsureTenantSettings(ctx, tenantID) })
}

func (s *Store) Settings(ctx context.Context, tenantID uuid.UUID) (commercial.Settings, error) {
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) { return q.ReadTenantSettings(ctx, tenantID) })
}

func (s *Store) SettingsForUpdate(ctx context.Context, tenantID uuid.UUID) (commercial.Settings, error) {
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) { return q.LockTenantSettings(ctx, tenantID) })
}

func (s *Store) UpdateScalars(ctx context.Context, tenantID uuid.UUID, recordVersion int64, p commercial.SettingsPatch) (commercial.Settings, error) {
	arg := sqlcgen.UpdateTenantScalarSettingsParams{TenantID: tenantID, RecordVersion: recordVersion,
		HandoverHoldDays: int4(p.HandoverHoldDays), DeletedDocumentRetentionDays: int4(p.DeletedDocumentRetentionDays),
		RecordRetentionYears: int4(p.RecordRetentionYears), WonReviewDays: int4(p.WonReviewDays)}
	if p.TwoPersonRule != nil {
		arg.TwoPersonRule = pgtype.Bool{Bool: *p.TwoPersonRule, Valid: true}
	}
	if p.SingleSeniorApprover != nil {
		arg.SingleSeniorApprover = pgtype.Bool{Bool: *p.SingleSeniorApprover, Valid: true}
	}
	if p.ReturnablesHardStop != nil {
		arg.ReturnablesHardStop = pgtype.Bool{Bool: *p.ReturnablesHardStop, Valid: true}
	}
	if p.BaseCurrency != nil {
		arg.BaseCurrency = pgtype.Text{String: *p.BaseCurrency, Valid: true}
	}
	arg.ClearWaiver, arg.WaiverID = p.ClearWaiver, pg.UUID(p.WaiverID)
	if p.BidCostCategories != nil {
		raw, err := json.Marshal(p.NewBidCostCategories())
		if err != nil {
			return commercial.Settings{}, err
		}
		arg.BidCostCategories = raw
	}
	if p.DeadlineWarningDays != nil {
		// The pooler's simple-protocol mode cannot encode []int32, so the offsets travel as text.
		for _, d := range *p.DeadlineWarningDays {
			arg.DeadlineWarningDays = append(arg.DeadlineWarningDays, strconv.Itoa(d))
		}
	}
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) { return q.UpdateTenantScalarSettings(ctx, arg) })
}

func (s *Store) ReplaceLimits(ctx context.Context, tenantID uuid.UUID, recordVersion int64, limits []commercial.ApprovalLimit) (commercial.Settings, error) {
	raw, err := json.Marshal(commercial.OrEmpty(limits))
	if err != nil {
		return commercial.Settings{}, err
	}
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) {
		return q.ReplaceApprovalLimits(ctx, sqlcgen.ReplaceApprovalLimitsParams{TenantID: tenantID, RecordVersion: recordVersion, ApprovalLimits: raw})
	})
}

func (s *Store) ReplacePositions(ctx context.Context, tenantID uuid.UUID, recordVersion int64, positions []commercial.ContractPosition) (commercial.Settings, error) {
	raw, err := json.Marshal(commercial.OrEmpty(positions))
	if err != nil {
		return commercial.Settings{}, err
	}
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) {
		return q.ReplaceContractPositions(ctx, sqlcgen.ReplaceContractPositionsParams{TenantID: tenantID, RecordVersion: recordVersion, ContractPositions: raw})
	})
}

func (s *Store) ReplaceRates(ctx context.Context, tenantID uuid.UUID, recordVersion int64, rates []commercial.ExchangeRate) (commercial.Settings, error) {
	raw, err := json.Marshal(commercial.OrEmpty(rates))
	if err != nil {
		return commercial.Settings{}, err
	}
	return s.read(ctx, func(q *sqlcgen.Queries) (sqlcgen.TenantSetting, error) {
		return q.ReplaceExchangeRates(ctx, sqlcgen.ReplaceExchangeRatesParams{TenantID: tenantID, RecordVersion: recordVersion, ExchangeRates: raw})
	})
}

func (s *Store) OpenWaiver(ctx context.Context, w commercial.Waiver) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.InsertTwoPersonRuleWaiver(ctx, sqlcgen.InsertTwoPersonRuleWaiverParams{
			ID: w.ID, TenantID: w.TenantID, SwitchedOffAt: w.SwitchedOffAt, SwitchedOffBy: w.SwitchedOffBy, Protected: w.Protected,
		})
	})
}

func (s *Store) CloseWaiver(ctx context.Context, tenantID, waiverID uuid.UUID, at time.Time) error {
	var closed int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		closed, e = q.CloseTwoPersonRuleWaiver(ctx, sqlcgen.CloseTwoPersonRuleWaiverParams{
			SwitchedOnAt: pg.Timestamp(&at), TenantID: tenantID, ID: waiverID,
		})
		return e
	})
	if err == nil && closed == 0 {
		return commercial.ErrNotFound
	}
	return err
}

func (s *Store) Waiver(ctx context.Context, tenantID, waiverID uuid.UUID) (commercial.Waiver, error) {
	var row sqlcgen.GetTwoPersonRuleWaiverRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTwoPersonRuleWaiver(ctx, sqlcgen.GetTwoPersonRuleWaiverParams{TenantID: tenantID, ID: waiverID})
		return e
	})
	return commercial.Waiver{ID: row.ID, TenantID: tenantID, Protected: row.Protected}, err
}

// read runs a query that returns the settings row and converts it.
func (s *Store) read(ctx context.Context, fn func(*sqlcgen.Queries) (sqlcgen.TenantSetting, error)) (commercial.Settings, error) {
	var row sqlcgen.TenantSetting
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = fn(q)
		return e
	})
	if err != nil {
		return commercial.Settings{}, err
	}
	return settings(row)
}

func settings(r sqlcgen.TenantSetting) (commercial.Settings, error) {
	out := commercial.Settings{
		TenantID: r.TenantID, TwoPersonRule: r.TwoPersonRule, HandoverHoldDays: int(r.HandoverHoldDays),
		DeletedDocumentRetentionDays: int(r.DeletedDocumentRetentionDays), RecordRetentionYears: int(r.RecordRetentionYears),
		WonReviewDays: int(r.WonReviewDays), RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
		TwoPersonRuleWaiverID: pg.FromUUID(r.TwoPersonRuleWaiverID), SingleSeniorApprover: r.SingleSeniorApprover,
		ReturnablesHardStop: r.ReturnablesHardStop,
	}
	if r.BaseCurrency.Valid {
		out.BaseCurrency = &r.BaseCurrency.String
	}
	for _, d := range r.DeadlineWarningDays {
		out.DeadlineWarningDays = append(out.DeadlineWarningDays, int(d))
	}
	if err := json.Unmarshal(r.ApprovalLimits, &out.ApprovalLimits); err != nil {
		return out, err
	}
	if err := json.Unmarshal(r.ExchangeRates, &out.ExchangeRates); err != nil {
		return out, err
	}
	if err := json.Unmarshal(r.BidCostCategories, &out.BidCostCategories); err != nil {
		return out, err
	}
	return out, json.Unmarshal(r.ContractPositions, &out.ContractPositions)
}

func int4(v *int) pgtype.Int4 {
	if v == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(*v), Valid: true} //nolint:gosec // a range the domain checked
}
