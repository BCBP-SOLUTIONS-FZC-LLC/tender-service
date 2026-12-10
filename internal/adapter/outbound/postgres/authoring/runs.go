package authoring

import (
	"context"
	"encoding/json"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

var levelNames = map[identity.Level]string{
	identity.LevelPreparator: "preparator", identity.LevelReviewer: "reviewer", identity.LevelApprover: "approver",
}

func (s *Store) InsertRun(ctx context.Context, r authoring.Run) (authoring.Run, error) {
	depts := make(map[string]string, len(r.StarterDepartments))
	for d, lvl := range r.StarterDepartments {
		depts[d.String()] = levelNames[lvl]
	}
	deptJSON, err := json.Marshal(depts)
	if err != nil {
		return authoring.Run{}, err
	}
	recipients := r.Recipients
	if recipients == nil {
		recipients = []authoring.Recipient{}
	}
	recJSON, err := json.Marshal(recipients)
	if err != nil {
		return authoring.Run{}, err
	}
	out, err := s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.InsertAutomationRun(ctx, sqlcgen.InsertAutomationRunParams{
			ID: r.ID, TenantID: r.TenantID, DeliverableID: r.DeliverableID, StartedBySubjectID: r.StartedBy,
			StarterTenantRoles: nonNil(r.StarterRoles), StarterDepartments: deptJSON, Plan: r.Plan, FeatureFlags: nonNil(r.FeatureFlags),
			ResidencyMode: r.Residency, PrincipalID: r.PrincipalID, Recipients: recJSON, AutoReleaseOutline: r.AutoRelease,
		})
	})
	if pgcommon.IsUniqueViolation(err) {
		return out, authoring.ErrRunLive
	}
	return out, err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Store) Run(ctx context.Context, tenantID, runID uuid.UUID) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.GetAutomationRun(ctx, sqlcgen.GetAutomationRunParams{TenantID: tenantID, RunID: runID})
	})
}

func (s *Store) LiveRun(ctx context.Context, tenantID, deliverableID uuid.UUID) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.GetLiveRunOfDeliverable(ctx, sqlcgen.GetLiveRunOfDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID})
	})
}

func (s *Store) RunByGeneration(ctx context.Context, tenantID uuid.UUID, generationID string) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.GetAutomationRunByGeneration(ctx, sqlcgen.GetAutomationRunByGenerationParams{TenantID: tenantID, GenerationID: pg.Text(&generationID)})
	})
}

func (s *Store) Runs(ctx context.Context, tenantID, deliverableID, after uuid.UUID, limit int) ([]authoring.Run, error) {
	var rows []sqlcgen.AutomationRun
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListAutomationRunsOfDeliverable(ctx, sqlcgen.ListAutomationRunsOfDeliverableParams{
			TenantID: tenantID, DeliverableID: deliverableID, AfterID: after, PageSize: int32(limit), //nolint:gosec // a page size of at most 101
		})
		return e
	})
	return mapAll(rows, run), err
}

func (s *Store) SetRunGeneration(ctx context.Context, r authoring.Run, generationID, artefactID string) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.SetRunGeneration(ctx, sqlcgen.SetRunGenerationParams{
			GenerationID: pg.Text(&generationID), ArtefactID: pg.Text(&artefactID), TenantID: r.TenantID, RunID: r.ID,
		})
	})
}

func (s *Store) ReleaseOutline(ctx context.Context, r authoring.Run, version int, by uuid.UUID, automatic bool) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.ReleaseRunOutline(ctx, sqlcgen.ReleaseRunOutlineParams{
			OutlineVersion: pgtype.Int4{Int32: int32(version), Valid: true}, ReleasedBySubjectID: pg.UUID(&by), //nolint:gosec // an outline version
			ReleasedAutomatically: pgtype.Bool{Bool: automatic, Valid: true}, TenantID: r.TenantID, RunID: r.ID,
		})
	})
}

func (s *Store) EndRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.EndAutomationRun(ctx, sqlcgen.EndAutomationRunParams{
			EndedAt: pg.Timestamp(&at), EndReason: sqlcgen.NullAutomationEndReason{AutomationEndReason: sqlcgen.AutomationEndReason(reason), Valid: true},
			TenantID: r.TenantID, RunID: r.ID,
		})
	})
}

func (s *Store) EndStartingRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error) {
	return s.oneRun(ctx, func(q *sqlcgen.Queries) (sqlcgen.AutomationRun, error) {
		return q.EndStartingAutomationRun(ctx, sqlcgen.EndStartingAutomationRunParams{
			EndedAt: pg.Timestamp(&at), EndReason: sqlcgen.NullAutomationEndReason{AutomationEndReason: sqlcgen.AutomationEndReason(reason), Valid: true},
			TenantID: r.TenantID, RunID: r.ID,
		})
	})
}

func (s *Store) EndStartingRuns(ctx context.Context, tenantID, tenderID uuid.UUID) ([]authoring.Run, error) {
	var rows []sqlcgen.AutomationRun
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.EndStartingRunsOfTender(ctx, sqlcgen.EndStartingRunsOfTenderParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return mapAll(rows, run), err
}

func (s *Store) RemoveRunRecipient(ctx context.Context, tenantID, userID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, err := q.RemoveRunRecipient(ctx, sqlcgen.RemoveRunRecipientParams{TenantID: tenantID, UserID: userID.String()})
		return err
	})
}

func (s *Store) StartingRunOfTender(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.StartingRunOfTender(ctx, sqlcgen.StartingRunOfTenderParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return ok, err
}

func secs(d time.Duration) int32 { return int32(d / time.Second) } //nolint:gosec // a lease of minutes

func (s *Store) ClaimStartingRuns(ctx context.Context, older, lease time.Duration, batch int) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimStartingRunsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimStartingRuns(ctx, sqlcgen.ClaimStartingRunsParams{OlderSeconds: secs(older), Batch: int32(batch), LeaseSeconds: secs(lease)}) //nolint:gosec // a batch size
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimStartingRunsRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.RunID}
	}), err
}

func (s *Store) ClaimStartedRuns(ctx context.Context, older, lease time.Duration, batch int) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimStartedRunsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimStartedRuns(ctx, sqlcgen.ClaimStartedRunsParams{OlderSeconds: secs(older), Batch: int32(batch), LeaseSeconds: secs(lease)}) //nolint:gosec // a batch size
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimStartedRunsRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.RunID}
	}), err
}

func (s *Store) ClaimRunsToCancel(ctx context.Context, lease time.Duration, batch int) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimRunsToCancelRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimRunsToCancel(ctx, sqlcgen.ClaimRunsToCancelParams{Batch: int32(batch), LeaseSeconds: secs(lease)}) //nolint:gosec // a batch size
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimRunsToCancelRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.RunID}
	}), err
}

func (s *Store) ClaimUnappliedSteps(ctx context.Context, lease time.Duration, batch int) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimUnappliedStepsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimUnappliedSteps(ctx, sqlcgen.ClaimUnappliedStepsParams{Batch: int32(batch), LeaseSeconds: secs(lease)}) //nolint:gosec // a batch size
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClaimUnappliedStepsRow) portauth.Ref {
		return portauth.Ref{TenantID: r.TenantID, ID: r.TerminalFailureID}
	}), err
}

func (s *Store) UpsertCitation(ctx context.Context, c authoring.Citation) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.UpsertGenerationCitation(ctx, sqlcgen.UpsertGenerationCitationParams{
			TenantID: c.TenantID, GenerationID: c.GenerationID, SectionID: c.SectionID, ArtefactID: c.ArtefactID,
			VersionNo: int32(c.VersionNo), CitedDocumentVersionIds: pg.UUIDs(c.Cited), //nolint:gosec // an artefact version
		})
	})
}

func (s *Store) Citation(ctx context.Context, tenantID uuid.UUID, generationID string) (authoring.Citation, error) {
	var r sqlcgen.GenerationCitation
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetGenerationCitation(ctx, sqlcgen.GetGenerationCitationParams{TenantID: tenantID, GenerationID: generationID})
		return e
	})
	return authoring.Citation{
		TenantID: r.TenantID, GenerationID: r.GenerationID, SectionID: r.SectionID, ArtefactID: r.ArtefactID, VersionNo: int(r.VersionNo),
		Cited: r.CitedDocumentVersionIds,
	}, err
}

// DeleteExpiredCitations removes up to limit generation_citation rows past expires_at in the caller's
// transaction (§15.2 pruning).
func (s *Store) DeleteExpiredCitations(ctx context.Context, limit int) (int64, error) {
	tx, ok := pg.TxFrom(ctx)
	if !ok {
		return 0, pg.ErrNoTx
	}
	return sqlcgen.New(tx).DeleteExpiredGenerationCitations(ctx, int32(limit)) //nolint:gosec // a configured batch size
}

func (s *Store) GenerationRecorded(ctx context.Context, tenantID, sectionID uuid.UUID, generationID string, sectionVersion *string) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.ContentVersionOfGeneration(ctx, sqlcgen.ContentVersionOfGenerationParams{
			TenantID: tenantID, SectionID: sectionID, GenerationID: pg.Text(&generationID), GenerationSectionVersion: pg.Text(sectionVersion),
		})
		return e
	})
	return ok, err
}

func (s *Store) oneRun(ctx context.Context, fn func(*sqlcgen.Queries) (sqlcgen.AutomationRun, error)) (authoring.Run, error) {
	var row sqlcgen.AutomationRun
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = fn(q)
		return e
	})
	return run(row), err
}

func run(r sqlcgen.AutomationRun) authoring.Run {
	out := authoring.Run{
		ID: r.ID, TenantID: r.TenantID, DeliverableID: r.DeliverableID, GenerationID: pg.FromText(r.GenerationID),
		ArtefactID: pg.FromText(r.ArtefactID), StartedBy: r.StartedBySubjectID, StarterRoles: r.StarterTenantRoles, Plan: r.Plan,
		FeatureFlags: r.FeatureFlags, Residency: r.ResidencyMode, PrincipalID: r.PrincipalID, AutoRelease: r.AutoReleaseOutline,
		OutlineReleasedBy: pg.FromUUID(r.OutlineReleasedBySubjectID), OutlineReleasedAt: pg.FromTimestamp(r.OutlineReleasedAt),
		EndedAt: pg.FromTimestamp(r.EndedAt), RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}
	if r.OutlineVersion.Valid {
		v := int(r.OutlineVersion.Int32)
		out.OutlineVersion = &v
	}
	if r.OutlineReleasedAutomatically.Valid {
		b := r.OutlineReleasedAutomatically.Bool
		out.OutlineAutomatic = &b
	}
	if r.EndReason.Valid {
		reason := string(r.EndReason.AutomationEndReason)
		out.EndReason = &reason
	}
	var depts map[string]string
	if json.Unmarshal(r.StarterDepartments, &depts) == nil {
		out.StarterDepartments = map[uuid.UUID]identity.Level{}
		for d, lvl := range depts {
			if id, err := uuid.Parse(d); err == nil {
				out.StarterDepartments[id] = identity.ParseLevel(lvl)
			}
		}
	}
	_ = json.Unmarshal(r.Recipients, &out.Recipients)
	return out
}
