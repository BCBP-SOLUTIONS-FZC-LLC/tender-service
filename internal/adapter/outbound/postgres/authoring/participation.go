package authoring

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

func (s *Store) Questions(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.QuestionFilter) ([]authoring.Question, error) {
	p := sqlcgen.ListParticipationQuestionsParams{
		TenantID: tenantID, TenderID: tenderID, StageID: pg.UUID(f.StageID), AfterID: f.After,
		PageSize: int32(f.Limit), //nolint:gosec // a page size of at most 101
	}
	if f.State != nil {
		p.State = sqlcgen.NullParticipationState{ParticipationState: sqlcgen.ParticipationState(*f.State), Valid: true}
	}
	var rows []sqlcgen.ListParticipationQuestionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListParticipationQuestions(ctx, p)
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListParticipationQuestionsRow) authoring.Question {
		return question(sqlcgen.GetParticipationQuestionRow{
			ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, StageID: r.StageID, PackageID: r.PackageID,
			DeliverableKey: r.DeliverableKey, DepartmentID: r.DepartmentID, NodeKey: r.NodeKey, ProfileVersion: r.ProfileVersion,
			Plan: r.Plan, State: r.State, AnsweredBySubjectID: r.AnsweredBySubjectID, AnsweredAt: r.AnsweredAt,
			DeliverableID: r.DeliverableID, StepCompletedAt: r.StepCompletedAt, RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
			WorkflowInstanceID: r.WorkflowInstanceID,
		})
	}), err
}

func (s *Store) Question(ctx context.Context, tenantID, questionID uuid.UUID) (authoring.Question, error) {
	var r sqlcgen.GetParticipationQuestionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetParticipationQuestion(ctx, sqlcgen.GetParticipationQuestionParams{TenantID: tenantID, ID: questionID})
		return e
	})
	return question(r), err
}

func (s *Store) LockQuestion(ctx context.Context, tenantID, tenderID, questionID uuid.UUID) (authoring.Question, error) {
	var r sqlcgen.LockParticipationQuestionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.LockParticipationQuestion(ctx, sqlcgen.LockParticipationQuestionParams{TenantID: tenantID, TenderID: tenderID, ID: questionID})
		return e
	})
	return question(sqlcgen.GetParticipationQuestionRow(r)), err
}

func (s *Store) AnswerQuestion(ctx context.Context, qu authoring.Question, state authoring.QuestionState, by uuid.UUID, deliverableID *uuid.UUID) (authoring.Question, error) {
	var r sqlcgen.ParticipationQuestion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.AnswerParticipationQuestion(ctx, sqlcgen.AnswerParticipationQuestionParams{
			State: sqlcgen.ParticipationState(state), AnsweredBySubjectID: pg.UUID(&by), DeliverableID: pg.UUID(deliverableID),
			TenantID: qu.TenantID, ID: qu.ID, RecordVersion: qu.RecordVersion,
		})
		return e
	})
	out := question(sqlcgen.GetParticipationQuestionRow{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, StageID: r.StageID, PackageID: r.PackageID, DeliverableKey: r.DeliverableKey,
		DepartmentID: r.DepartmentID, NodeKey: r.NodeKey, ProfileVersion: r.ProfileVersion, Plan: r.Plan, State: r.State,
		AnsweredBySubjectID: r.AnsweredBySubjectID, AnsweredAt: r.AnsweredAt, DeliverableID: r.DeliverableID,
		StepCompletedAt: r.StepCompletedAt, RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	})
	out.InstanceID, out.StageEnded = qu.InstanceID, qu.StageEnded
	return out, err
}

func (s *Store) SetQuestionStepCompleted(ctx context.Context, tenantID, questionID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetParticipationStepCompleted(ctx, sqlcgen.SetParticipationStepCompletedParams{TenantID: tenantID, ID: questionID})
	})
}

func (s *Store) ClaimParticipationSteps(ctx context.Context, lease time.Duration, batch int) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimParticipationStepsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimParticipationSteps(ctx, sqlcgen.ClaimParticipationStepsParams{Batch: int32(batch), LeaseSeconds: secs(lease)}) //nolint:gosec // a batch size
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimParticipationStepsRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.QuestionID}
	}), err
}

func question(r sqlcgen.GetParticipationQuestionRow) authoring.Question {
	out := authoring.Question{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, StageID: r.StageID, PackageID: pg.FromUUID(r.PackageID),
		DeliverableKey: r.DeliverableKey, DepartmentID: r.DepartmentID, NodeKey: r.NodeKey, ProfileVersion: r.ProfileVersion,
		State: authoring.QuestionState(r.State), AnsweredBy: pg.FromUUID(r.AnsweredBySubjectID), AnsweredAt: pg.FromTimestamp(r.AnsweredAt),
		DeliverableID: pg.FromUUID(r.DeliverableID), StepCompletedAt: pg.FromTimestamp(r.StepCompletedAt), RecordVersion: r.RecordVersion,
		CreatedAt: r.CreatedAt, StageEnded: r.StageEndedAt.Valid, InstanceID: pg.FromUUID(r.WorkflowInstanceID),
	}
	_ = json.Unmarshal(r.Plan, &out.Plan)
	return out
}

func (s *Store) Preferences(ctx context.Context, tenantID, userID uuid.UUID, capability *string, after uuid.UUID, limit int) ([]authoring.Preference, error) {
	var rows []sqlcgen.DraftingPreference
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDraftingPreferences(ctx, sqlcgen.ListDraftingPreferencesParams{
			TenantID: tenantID, UserID: userID, Capability: pg.Text(capability), AfterID: after, PageSize: int32(limit), //nolint:gosec // a page size
		})
		return e
	})
	return mapAll(rows, preference), err
}

func (s *Store) UpsertPreference(ctx context.Context, p authoring.Preference) (authoring.Preference, error) {
	var r sqlcgen.DraftingPreference
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.UpsertDraftingPreference(ctx, sqlcgen.UpsertDraftingPreferenceParams{
			ID: p.ID, TenantID: p.TenantID, UserID: p.UserID, Capability: p.Capability, Automation: p.Automation,
		})
		return e
	})
	return preference(r), err
}

func (s *Store) DeletePreference(ctx context.Context, tenantID, userID uuid.UUID, capability string) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.DeleteDraftingPreference(ctx, sqlcgen.DeleteDraftingPreferenceParams{TenantID: tenantID, UserID: userID, Capability: capability})
		return e
	})
	return n > 0, err
}

func (s *Store) DeletePreferencesOfUser(ctx context.Context, tenantID, userID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.DeleteDraftingPreferencesOfUser(ctx, sqlcgen.DeleteDraftingPreferencesOfUserParams{TenantID: tenantID, UserID: userID})
		return err
	})
}

func preference(r sqlcgen.DraftingPreference) authoring.Preference {
	return authoring.Preference{
		ID: r.ID, TenantID: r.TenantID, UserID: r.UserID, Capability: r.Capability, Automation: r.Automation,
		RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}

func (s *Store) AddendumQueue(ctx context.Context, tenantID uuid.UUID, tenderID *uuid.UUID, afterAt time.Time, after uuid.UUID, limit int) ([]authoring.AddendumItem, error) {
	var rows []sqlcgen.ListAddendumReviewQueueRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListAddendumReviewQueue(ctx, sqlcgen.ListAddendumReviewQueueParams{
			TenantID: tenantID, TenderID: pg.UUID(tenderID), AfterReceivedAt: afterAt, AfterID: after, PageSize: int32(limit), //nolint:gosec // a page size
		})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListAddendumReviewQueueRow) authoring.AddendumItem {
		return authoring.AddendumItem{
			VersionID: r.ID, TenderID: uuidOf(r.TenderID), TenderTitle: r.TenderTitle, Restricted: r.Restricted, DocumentID: r.DocumentID,
			VersionNo: int(r.VersionNo), Name: pg.FromText(r.Name), DocumentRole: r.DocumentRole, ReceivedAt: r.ReceivedAt,
			Reasons: r.AddendumReasons,
		}
	}), err
}

func uuidOf(u pgtype.UUID) uuid.UUID {
	if p := pg.FromUUID(u); p != nil {
		return *p
	}
	return uuid.Nil
}

func (s *Store) ClaimProjectionChains(ctx context.Context, since *time.Time, after *portauth.Ref, batch int) ([]portauth.Ref, error) {
	p := sqlcgen.ClaimProjectionChainsParams{Since: pg.Timestamp(since), Batch: int32(batch)} //nolint:gosec // a batch size
	if after != nil {
		p.AfterTenant, p.AfterChain = pg.UUID(&after.TenantID), pg.UUID(&after.ID)
	}
	var rows []sqlcgen.ClaimProjectionChainsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimProjectionChains(ctx, p)
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimProjectionChainsRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.ChainKey}
	}), err
}

func (s *Store) ProjectionEntries(ctx context.Context, tenantID, chain uuid.UUID, afterSeq int64, limit int) ([]authoring.LogEntry, error) {
	var rows []sqlcgen.ListContentEntriesForReconcileRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListContentEntriesForReconcile(ctx, sqlcgen.ListContentEntriesForReconcileParams{
			TenantID: tenantID, ChainKey: chain, AfterSeq: afterSeq, PageSize: int32(limit), //nolint:gosec // a page size
			EntryTypes: []string{authoring.EntryContentSubmitted, authoring.EntryReviewRecorded},
		})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListContentEntriesForReconcileRow) authoring.LogEntry {
		return authoring.LogEntry{Seq: r.Seq, Type: r.EntryType, Payload: r.Payload}
	}), err
}

func (s *Store) ContentVersionRow(ctx context.Context, tenantID, versionID uuid.UUID) (authoring.ContentVersion, error) {
	var r sqlcgen.ContentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetContentVersionRowForReconcile(ctx, sqlcgen.GetContentVersionRowForReconcileParams{TenantID: tenantID, ContentVersionID: versionID})
		return e
	})
	return contentVersion(r), err
}

func (s *Store) OutcomeRow(ctx context.Context, tenantID, outcomeID uuid.UUID) (authoring.ReviewOutcome, error) {
	var r sqlcgen.ReviewOutcome
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetReviewOutcomeRowForReconcile(ctx, sqlcgen.GetReviewOutcomeRowForReconcileParams{TenantID: tenantID, OutcomeID: outcomeID})
		return e
	})
	return outcome(r), err
}

// PromotedItem reads the LibraryPromotionRecorded entry of a content version in the Tender's chain (§7.6.9 step 8).
func (s *Store) PromotedItem(ctx context.Context, tenantID, tenderID, contentVersionID uuid.UUID) (portauth.PromotedItem, error) {
	var row sqlcgen.GetLibraryPromotionEntryRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetLibraryPromotionEntry(ctx, sqlcgen.GetLibraryPromotionEntryParams{
			TenantID: tenantID, ChainKey: tenderID, ContentVersionID: contentVersionID.String(),
		})
		return e
	})
	if err != nil {
		return portauth.PromotedItem{}, err
	}
	var p struct {
		ItemID    uuid.UUID `json:"library_item_id"`
		VersionID uuid.UUID `json:"library_item_version_id"`
		VersionNo int       `json:"library_item_version_no"`
	}
	if err := json.Unmarshal(row.Payload, &p); err != nil {
		return portauth.PromotedItem{}, err
	}
	return portauth.PromotedItem{LibraryItem: portauth.LibraryItem{ItemID: p.ItemID, VersionID: p.VersionID, VersionNo: p.VersionNo}, PromotedAt: row.OccurredAt}, nil
}
