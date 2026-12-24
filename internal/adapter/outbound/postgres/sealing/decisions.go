package sealing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var _ portseal.DecisionStore = (*Store)(nil)

// StepDecided reports whether a decision of the Stage that is not cancelled names the step key.
func (s *Store) StepDecided(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, stepKey string) (bool, error) {
	var decided bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		decided, err = q.StageStepHasDecision(ctx, sqlcgen.StageStepHasDecisionParams{
			TenantID: tenantID, TenderID: tenderID, StageID: pg.UUID(&stageID), StepKey: pg.Text(&stepKey),
		})
		return err
	})
	return decided, err
}

func (s *Store) InsertDecision(ctx context.Context, d sealing.Decision) (sealing.Decision, error) {
	inputs, err := json.Marshal(d.Inputs)
	if err != nil {
		return d, err
	}
	p := sqlcgen.InsertDecisionRecordParams{
		ID: d.ID, TenantID: d.TenantID, TenderID: d.TenderID, Kind: sqlcgen.DecisionKind(d.Kind), Outcome: d.Outcome,
		State: sqlcgen.DecisionState(d.State), StageID: pg.UUID(d.StageID), StepKey: pg.Text(d.StepKey), DeliverableID: pg.UUID(d.DeliverableID),
		OfferRound: int4(d.OfferRound), PackageID: pg.UUID(d.PackageID), InvitationID: pg.UUID(d.InvitationID),
		RiskProfileID: pg.UUID(d.RiskProfileID), AccountableSubjectID: d.AccountableID, TakenAt: d.TakenAt, AuthTime: d.AuthTime,
		Inputs: inputs, RationaleHash: d.RationaleHash, CanonicalHash: pg.Text(d.CanonicalHash), Seal: d.Seal,
		SealKeyVersion: int4(d.SealKeyVersion), TimestampToken: d.TimestampToken, SealedAt: pg.Timestamp(d.SealedAt), Protected: d.Protected,
		SealVersion: int4(d.SealVersion), TsaProfile: pg.Text(d.TSAProfile),
	}
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.InsertDecisionRecord(ctx, p); err != nil {
			return err
		}
		for _, sl := range d.Slots {
			if err := q.InsertDecisionApproval(ctx, sqlcgen.InsertDecisionApprovalParams{
				ID: sl.ID, TenantID: d.TenantID, DecisionID: d.ID, ApproverRole: pg.Text(sl.ApproverRole),
				DepartmentID: pg.UUID(sl.DepartmentID), RoleLevel: pg.Text(sl.RoleLevel),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if pgcommon.IsUniqueViolation(err) {
		return d, sealing.ErrDecisionTaken
	}
	if err != nil {
		return d, err
	}
	return s.Decision(ctx, d.TenantID, d.ID)
}

func (s *Store) Decision(ctx context.Context, tenantID, id uuid.UUID) (sealing.Decision, error) {
	var out sealing.Decision
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetDecision(ctx, sqlcgen.GetDecisionParams{TenantID: tenantID, ID: id})
		if err != nil {
			return err
		}
		withSlots, err := slotsOf(ctx, q, tenantID, []sqlcgen.DecisionRecord{row})
		if err != nil {
			return err
		}
		out = withSlots[0]
		return nil
	})
	return out, err
}

func (s *Store) Decisions(ctx context.Context, tenantID, tenderID uuid.UUID, f portseal.DecisionFilter) ([]sealing.Decision, error) {
	p := sqlcgen.ListDecisionsByTenderParams{TenantID: tenantID, TenderID: tenderID, PageSize: int32(f.Limit)} //nolint:gosec // a page size
	if f.Kind != nil {
		p.Kind = sqlcgen.NullDecisionKind{DecisionKind: sqlcgen.DecisionKind(*f.Kind), Valid: true}
	}
	if f.State != nil {
		p.State = sqlcgen.NullDecisionState{DecisionState: sqlcgen.DecisionState(*f.State), Valid: true}
	}
	if f.After != nil {
		p.CursorTakenAt = pg.Timestamp(&f.After.TakenAt)
		p.CursorID = pg.UUID(&f.After.ID)
	}
	var out []sealing.Decision
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListDecisionsByTender(ctx, p)
		if err != nil {
			return err
		}
		out, err = slotsOf(ctx, q, tenantID, rows)
		return err
	})
	return out, err
}

func (s *Store) CancelByAuthor(ctx context.Context, tenantID, id, by uuid.UUID, at time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.CancelDecisionByAuthor(ctx, sqlcgen.CancelDecisionByAuthorParams{TenantID: tenantID, ID: id, CancelledBySubjectID: pg.UUID(&by),
			CancelledAt: pg.Timestamp(&at)})
		return err
	})
}

func (s *Store) CancelOnClose(ctx context.Context, tenantID, tenderID uuid.UUID, at time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.CancelAwaitingDecisionsOnClose(ctx, sqlcgen.CancelAwaitingDecisionsOnCloseParams{TenantID: tenantID, TenderID: tenderID,
			CancelledAt: pg.Timestamp(&at)})
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return err
	})
	return ids, err
}

func (s *Store) LiveBidDecision(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.GetBidOrNoBidDecision(ctx, sqlcgen.GetBidOrNoBidDecisionParams{TenantID: tenantID, TenderID: tenderID})
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) LatestRiskProfile(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.RiskRef, error) {
	var ref *sealing.RiskRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetLatestRiskProfile(ctx, sqlcgen.GetLatestRiskProfileParams{TenantID: tenantID, TenderID: tenderID})
		if err != nil {
			return err
		}
		ref = &sealing.RiskRef{ID: row.ID, Version: int(row.VersionNo), Score: numeric(row.Score), RuleVersion: row.RuleVersion}
		return nil
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	return ref, err
}

func (s *Store) RiskProfile(ctx context.Context, tenantID, tenderID, id uuid.UUID) (sealing.RiskRef, error) {
	var ref sealing.RiskRef
	err := s.qt(ctx, tenantID, func(q *sqlcgen.Queries) error {
		row, err := q.GetRiskProfileRef(ctx, sqlcgen.GetRiskProfileRefParams{TenantID: tenantID, TenderID: tenderID, ID: id})
		ref = sealing.RiskRef{ID: row.ID, Version: int(row.VersionNo), Score: numeric(row.Score), RuleVersion: row.RuleVersion}
		return err
	})
	return ref, err
}

func (s *Store) LimitSettings(ctx context.Context, tenantID uuid.UUID) (sealing.LimitSettings, error) {
	var row sqlcgen.GetLimitSettingsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		row, err = q.GetLimitSettings(ctx, tenantID)
		return err
	})
	// The read always answers one row: a tenant with no settings row has the defaults (§7.6.14 step 1).
	if err != nil {
		return sealing.LimitSettings{}, err
	}
	out := sealing.LimitSettings{SingleSeniorApprover: row.SingleSeniorApprover, RecordVersion: row.RecordVersion}
	if row.BaseCurrency.Valid {
		out.BaseCurrency = &row.BaseCurrency.String
	}
	if err := json.Unmarshal(row.ExchangeRates, &out.Rates); err != nil {
		return out, err
	}
	return out, json.Unmarshal(row.ApprovalLimits, &out.Limits)
}

func (s *Store) ShareSettingsVersion(ctx context.Context, tenantID uuid.UUID) (int64, error) {
	var version int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		if err := q.EnsureDecisionSettings(ctx, tenantID); err != nil {
			return err
		}
		var err error
		version, err = q.ShareSettingsVersion(ctx, tenantID)
		return err
	})
	return version, err
}

func (s *Store) FavourableAwardValue(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.Money, error) {
	var row sqlcgen.GetFavourableAwardValueRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		row, err = q.GetFavourableAwardValue(ctx, sqlcgen.GetFavourableAwardValueParams{TenantID: tenantID, TenderID: tenderID})
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &sealing.Money{Amount: numeric(row.ContractValue)}
	if row.Currency.Valid {
		out.Currency = &row.Currency.String
	}
	return out, nil
}

func (s *Store) CurrentValidityRequest(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.ValidityRequest, error) {
	var out *sealing.ValidityRequest
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetCurrentResponseOfKind(ctx, sqlcgen.GetCurrentResponseOfKindParams{TenantID: tenantID, TenderID: tenderID,
			Kind: sqlcgen.ResponseKindValidityExtensionRequest})
		if err != nil {
			return err
		}
		if row.RequestedValidUntil.Valid {
			out = &sealing.ValidityRequest{ID: row.ID, ValidUntil: row.RequestedValidUntil.Time}
		}
		return nil
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	return out, err
}

func (s *Store) CurrentRevisedOfferRequest(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error) {
	var out *uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetCurrentResponseOfKind(ctx, sqlcgen.GetCurrentResponseOfKindParams{TenantID: tenantID, TenderID: tenderID,
			Kind: sqlcgen.ResponseKindRevisedOfferRequest})
		if err == nil {
			out = &row.ID
		}
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	return out, err
}

func (s *Store) DecisionForUpdate(ctx context.Context, tenantID, id uuid.UUID) (sealing.Decision, error) {
	var out sealing.Decision
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetDecisionForUpdate(ctx, sqlcgen.GetDecisionForUpdateParams{TenantID: tenantID, ID: id})
		if err != nil {
			return err
		}
		withSlots, err := slotsOf(ctx, q, tenantID, []sqlcgen.DecisionRecord{row})
		if err != nil {
			return err
		}
		out = withSlots[0]
		return nil
	})
	return out, err
}

func (s *Store) FillSlot(ctx context.Context, tenantID, decisionID uuid.UUID, slot sealing.Slot) (bool, error) {
	warnings := slot.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.FillDecisionApproval(ctx, sqlcgen.FillDecisionApprovalParams{
			ApproverSubjectID: pg.UUID(slot.ApprovedBy), ApprovedAt: pg.Timestamp(slot.ApprovedAt), AuthTime: pg.Timestamp(slot.AuthTime),
			Warnings: warnings, TenantID: tenantID, ID: slot.ID, DecisionID: decisionID,
		})
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) SealAwaiting(ctx context.Context, tenantID, id uuid.UUID, seal sealing.Seal) error {
	version := seal.KeyVersion
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.SealAwaitingDecision(ctx, sqlcgen.SealAwaitingDecisionParams{
			CanonicalHash: pg.Text(&seal.Hash), Seal: seal.Signature, SealKeyVersion: int4(&version), TimestampToken: seal.Token,
			SealedAt: pg.Timestamp(&seal.SealedAt), SealVersion: int32(seal.Version), TsaProfile: seal.TSAProfile, //nolint:gosec // a format version
			TenantID: tenantID, ID: id,
		})
		return err
	})
}

func (s *Store) SetStepCompleted(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.SetDecisionStepCompleted(ctx, sqlcgen.SetDecisionStepCompletedParams{StepCompletedAt: pg.Timestamp(&at), TenantID: tenantID, ID: id})
		return err
	})
}

func (s *Store) SetStepTask(ctx context.Context, tenantID, id, taskID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetDecisionStepTask(ctx, sqlcgen.SetDecisionStepTaskParams{StepTaskID: pg.UUID(&taskID), TenantID: tenantID, ID: id})
	})
}

func (s *Store) ClaimStepRetries(ctx context.Context, lease time.Duration, batch int) ([]portseal.Ref, error) {
	var rows []sqlcgen.ClaimDecisionStepsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimDecisionSteps(ctx, sqlcgen.ClaimDecisionStepsParams{Batch: int32(batch), LeaseSeconds: int32(lease / time.Second)}) //nolint:gosec // a batch size and a lease of minutes
		return e
	})
	out := make([]portseal.Ref, len(rows))
	for i, r := range rows {
		out[i] = portseal.Ref{TenantID: r.TenantID, ID: r.DecisionID}
	}
	return out, err
}

func callerDepartments(departments map[uuid.UUID]string) (json.RawMessage, error) {
	type member struct {
		DepartmentID uuid.UUID `json:"department_id"`
		Level        string    `json:"level"`
	}
	list := make([]member, 0, len(departments))
	for d, l := range departments {
		list = append(list, member{DepartmentID: d, Level: l})
	}
	return json.Marshal(list)
}

func (s *Store) WaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string,
	after *sealing.WaitingItem, limit int,
) ([]sealing.WaitingItem, error) {
	depts, err := callerDepartments(departments)
	if err != nil {
		return nil, err
	}
	if roles == nil {
		roles = []string{}
	}
	p := sqlcgen.ListDecisionsWaitingOnMeParams{TenantID: tenantID, Roles: roles, CallerDepartments: depts, PageSize: int32(limit)} //nolint:gosec // a page size
	if after != nil {
		p.CursorTakenAt, p.CursorSlotID = pg.Timestamp(&after.TakenAt), pg.UUID(&after.SlotID)
	}
	var out []sealing.WaitingItem
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListDecisionsWaitingOnMe(ctx, p)
		for _, r := range rows {
			out = append(out, sealing.WaitingItem{
				DecisionID: r.DecisionID, TenderID: r.TenderID, TenderTitle: r.TenderTitle, TenderRestricted: r.TenderRestricted,
				Kind: sealing.DecisionKind(r.Kind), Outcome: r.Outcome, TakenAt: r.TakenAt, AccountableID: r.AccountableSubjectID, SlotID: r.SlotID,
				ApproverRole: pg.FromText(r.ApproverRole), DepartmentID: pg.FromUUID(r.DepartmentID), RoleLevel: pg.FromText(r.RoleLevel),
				EstimatedValue: pg.FromNumeric(r.EstimatedValue), EstimatedValueCurrency: pg.FromText(r.EstimatedValueCurrency),
				DeliverableID: pg.FromUUID(r.DeliverableID),
			})
		}
		return err
	})
	return out, err
}

func (s *Store) CountWaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string) (int, error) {
	depts, err := callerDepartments(departments)
	if err != nil {
		return 0, err
	}
	if roles == nil {
		roles = []string{}
	}
	var n int64
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountDecisionsWaitingOnMe(ctx, sqlcgen.CountDecisionsWaitingOnMeParams{TenantID: tenantID, Roles: roles, CallerDepartments: depts})
		return e
	})
	return int(n), err
}

// slotsOf reads the slots of the decisions in one query and maps the rows.
func slotsOf(ctx context.Context, q *sqlcgen.Queries, tenantID uuid.UUID, rows []sqlcgen.DecisionRecord) ([]sealing.Decision, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	slots := map[uuid.UUID][]sealing.Slot{}
	if len(ids) > 0 {
		srows, err := q.ListDecisionApprovalsForDecisions(ctx, sqlcgen.ListDecisionApprovalsForDecisionsParams{TenantID: tenantID,
			DecisionIds: pg.UUIDs(ids)})
		if err != nil {
			return nil, err
		}
		for _, r := range srows {
			slots[r.DecisionID] = append(slots[r.DecisionID], sealing.Slot{
				ID: r.ID, ApproverRole: pg.FromText(r.ApproverRole), DepartmentID: pg.FromUUID(r.DepartmentID), RoleLevel: pg.FromText(r.RoleLevel),
				ApprovedBy: pg.FromUUID(r.ApprovedBySubjectID), ApprovedAt: pg.FromTimestamp(r.ApprovedAt), AuthTime: pg.FromTimestamp(r.AuthTime),
				Warnings: r.Warnings,
			})
		}
	}
	out := make([]sealing.Decision, len(rows))
	for i, r := range rows {
		d, err := decision(r)
		if err != nil {
			return nil, err
		}
		d.Slots = slots[r.ID]
		out[i] = d
	}
	return out, nil
}

func decision(r sqlcgen.DecisionRecord) (sealing.Decision, error) {
	var inputs map[string]any
	if err := json.Unmarshal(r.Inputs, &inputs); err != nil {
		return sealing.Decision{}, err
	}
	d := sealing.Decision{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: sealing.DecisionKind(r.Kind), Outcome: r.Outcome,
		State: sealing.DecisionState(r.State), StageID: pg.FromUUID(r.StageID), StepKey: pg.FromText(r.StepKey),
		DeliverableID: pg.FromUUID(r.DeliverableID), OfferRound: fromInt4(r.OfferRound), PackageID: pg.FromUUID(r.PackageID),
		InvitationID: pg.FromUUID(r.InvitationID), RiskProfileID: pg.FromUUID(r.RiskProfileID), AccountableID: r.AccountableSubjectID,
		TakenAt: r.TakenAt, AuthTime: r.AuthTime, Inputs: inputs, RationaleHash: r.RationaleHash, Protected: r.Protected,
		CanonicalHash: pg.FromText(r.CanonicalHash), SealKeyVersion: fromInt4(r.SealKeyVersion), SealedAt: pg.FromTimestamp(r.SealedAt),
		StepTaskID: pg.FromUUID(r.StepTaskID), StepCompletedAt: pg.FromTimestamp(r.StepCompletedAt), CancelledAt: pg.FromTimestamp(r.CancelledAt),
		CancelledBy: pg.FromUUID(r.CancelledBySubjectID), CancelReason: pg.FromText(r.CancelReason), RecordVersion: r.RecordVersion,
	}
	if r.Seal != nil {
		version, profile := int(r.SealVersion), r.TsaProfile
		d.SealVersion, d.TSAProfile = &version, &profile
	}
	return d, nil
}

func int4(v *int) pgtype.Int4 {
	if v == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(*v), Valid: true} //nolint:gosec // a round or key version
}

func fromInt4(v pgtype.Int4) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int32)
	return &n
}

func numeric(n pgtype.Numeric) string {
	if s := pg.FromNumeric(n); s != nil {
		return *s
	}
	return ""
}
