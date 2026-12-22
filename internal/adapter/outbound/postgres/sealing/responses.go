package sealing

import (
	"context"
	"encoding/json"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var (
	_ portseal.ResponseStore = (*Store)(nil)
	_ portseal.References    = (*Store)(nil)
)

func (s *Store) InsertResponse(ctx context.Context, r sealing.Response) error {
	competitors, err := json.Marshal(nonNilCompetitors(r.Competitors))
	if err != nil {
		return err
	}
	value, err := pg.Numeric(r.ContractValue)
	if err != nil {
		return err
	}
	awarded, err := pg.Date(r.AwardedOn)
	if err != nil {
		return err
	}
	validUntil, err := pg.Date(r.RequestedValidUntil)
	if err != nil {
		return err
	}
	p := sqlcgen.InsertCounterpartyResponseParams{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: sqlcgen.ResponseKind(r.Kind), SubmissionID: pg.UUID(r.SubmissionID),
		DocumentVersionID: pg.UUID(r.DocumentVersionID), ReceivedAt: r.ReceivedAt, RecordedBySubjectID: r.RecordedBy,
		Favourable: pgBool(r.Favourable), AwardKind: awardKind(r.AwardKind), AwardedOn: awarded, ContractValue: value,
		Currency: pg.Text(r.Currency), ReasonCategory: pg.Text(r.ReasonCategory), Competitors: competitors, RequestedValidUntil: validUntil,
		SupersedesResponseID: pg.UUID(r.SupersedesID), Protected: pg.Text(r.Protected),
	}
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.InsertCounterpartyResponse(ctx, p)
		return err
	})
	if pgcommon.IsUniqueViolation(err) {
		return sealing.ErrAlreadySuperseded
	}
	return err
}

func (s *Store) Response(ctx context.Context, tenantID, id uuid.UUID) (sealing.Response, error) {
	var out sealing.Response
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetResponse(ctx, sqlcgen.GetResponseParams{TenantID: tenantID, ID: id})
		if err != nil {
			return err
		}
		out = response(sqlcgen.ListResponsesWithTextRow(row))
		return nil
	})
	return out, err
}

func (s *Store) Responses(ctx context.Context, tenantID, tenderID uuid.UUID, f sealing.ResponseFilter) ([]sealing.Response, error) {
	p := sqlcgen.ListResponsesWithTextParams{TenantID: tenantID, TenderID: tenderID, IncludeSuperseded: f.IncludeSuperseded,
		PageSize: int32(f.Limit)} //nolint:gosec // a page size
	if f.Kind != nil {
		p.Kind = sqlcgen.NullResponseKind{ResponseKind: sqlcgen.ResponseKind(*f.Kind), Valid: true}
	}
	if f.After != nil {
		p.CursorReceivedAt = pg.Timestamp(&f.After.ReceivedAt)
		p.CursorID = pg.UUID(&f.After.ID)
	}
	var out []sealing.Response
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListResponsesWithText(ctx, p)
		for _, row := range rows {
			out = append(out, response(row))
		}
		return err
	})
	return out, err
}

func (s *Store) SetWorkflowCompletion(ctx context.Context, tenantID, id uuid.UUID, completion string) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.SetResponseWorkflowCompletion(ctx, sqlcgen.SetResponseWorkflowCompletionParams{TenantID: tenantID, ID: id,
			WorkflowCompletion: pgtype.Text{String: completion, Valid: true}})
		return err
	})
	return n == 1, err
}

func (s *Store) SettleFailedCompletion(ctx context.Context, tenantID, id uuid.UUID, completion string) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		n, err = q.SettleFailedResponseWorkflowCompletion(ctx, sqlcgen.SettleFailedResponseWorkflowCompletionParams{TenantID: tenantID, ID: id,
			WorkflowCompletion: pgtype.Text{String: completion, Valid: true}})
		return err
	})
	return n == 1, err
}

func (s *Store) LetterOfAwardRecorded(ctx context.Context, tenantID, tenderID, exceptID uuid.UUID) (bool, error) {
	var recorded bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		recorded, err = q.LetterOfAwardRecorded(ctx, sqlcgen.LetterOfAwardRecordedParams{TenantID: tenantID, TenderID: tenderID, ExceptID: exceptID})
		return err
	})
	return recorded, err
}

func (s *Store) StandingAwards(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.Response, error) {
	var out []sealing.Response
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.StandingAwards(ctx, sqlcgen.StandingAwardsParams{TenantID: tenantID, TenderID: tenderID})
		for _, row := range rows {
			out = append(out, response(sqlcgen.ListResponsesWithTextRow(row)))
		}
		return err
	})
	return out, err
}

func (s *Store) LiveDocumentVersion(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error) {
	var live bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		live, err = q.IsLiveDocumentVersionForSealing(ctx, sqlcgen.IsLiveDocumentVersionForSealingParams{TenantID: tenantID, ID: versionID,
			TenderID: pg.UUID(&tenderID)})
		return err
	})
	return live, err
}

func (s *Store) CurrentSubmission(ctx context.Context, tenantID, tenderID, submissionID uuid.UUID) (bool, error) {
	var current bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		current, err = q.IsCurrentSubmissionOfTender(ctx, sqlcgen.IsCurrentSubmissionOfTenderParams{TenantID: tenantID, ID: submissionID,
			TenderID: tenderID})
		return err
	})
	return current, err
}

func response(r sqlcgen.ListResponsesWithTextRow) sealing.Response {
	out := sealing.Response{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: sealing.ResponseKind(r.Kind), SubmissionID: pg.FromUUID(r.SubmissionID),
		DocumentVersionID: pg.FromUUID(r.DocumentVersionID), ReceivedAt: r.ReceivedAt, RecordedBy: r.RecordedBySubjectID,
		AwardedOn: pg.FromDate(r.AwardedOn), ContractValue: pg.FromNumeric(r.ContractValue), Currency: pg.FromText(r.Currency),
		ReasonCategory: pg.FromText(r.ReasonCategory), RequestedValidUntil: pg.FromDate(r.RequestedValidUntil),
		SupersedesID: pg.FromUUID(r.SupersedesResponseID), WorkflowCompletion: pg.FromText(r.WorkflowCompletion),
		Protected: pg.FromText(r.Protected), Superseded: r.Superseded, CreatedAt: r.CreatedAt,
	}
	if r.Favourable.Valid {
		v := r.Favourable.Bool
		out.Favourable = &v
	}
	if r.AwardKind.Valid {
		v := string(r.AwardKind.AwardKind)
		out.AwardKind = &v
	}
	_ = json.Unmarshal(r.Competitors, &out.Competitors)
	if out.Competitors == nil {
		out.Competitors = []sealing.Competitor{}
	}
	return out
}

func nonNilCompetitors(c []sealing.Competitor) []sealing.Competitor {
	if c == nil {
		return []sealing.Competitor{}
	}
	return c
}

func pgBool(b *bool) pgtype.Bool {
	if b == nil {
		return pgtype.Bool{}
	}
	return pgtype.Bool{Bool: *b, Valid: true}
}

func awardKind(k *string) sqlcgen.NullAwardKind {
	if k == nil {
		return sqlcgen.NullAwardKind{}
	}
	return sqlcgen.NullAwardKind{AwardKind: sqlcgen.AwardKind(*k), Valid: true}
}
