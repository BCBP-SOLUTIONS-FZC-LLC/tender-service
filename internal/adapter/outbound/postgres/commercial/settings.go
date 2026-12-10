package commercial

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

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
	if p.BaseCurrency != nil {
		arg.BaseCurrency = pgtype.Text{String: *p.BaseCurrency, Valid: true}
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
	return out, json.Unmarshal(r.ContractPositions, &out.ContractPositions)
}

func int4(v *int) pgtype.Int4 {
	if v == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(*v), Valid: true} //nolint:gosec // a range the domain checked
}
