// Package authoring is the PostgreSQL store of the Authoring and Review module.
package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

type Store struct {
	pool *pgcommon.Pool
}

func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
	if errors.Is(err, pgcommon.ErrNoRows) {
		return authoring.ErrNotFound
	}
	return err
}

func (s *Store) InsertDeliverable(ctx context.Context, d authoring.Deliverable) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertDeliverable(ctx, sqlcgen.InsertDeliverableParams{
			ID: d.ID, TenantID: d.TenantID, TenderID: d.TenderID, StageID: d.StageID, PackageID: pg.UUID(d.PackageID),
			DeliverableKey: d.Key, Title: d.Title, SkeletonKey: pg.Text(d.SkeletonKey), ProfileVersion: d.ProfileVersion,
			Eligibility: sqlcgen.Eligibility(d.Eligibility), NativeFile: d.NativeFile, OwningDepartmentID: d.OwningDepartmentID,
			ContributingDepartmentIds: pg.UUIDs(d.ContributingDepartments), PrepareNodeKey: pg.Text(d.Nodes.Prepare),
			ReviewNodeKey: pg.Text(d.Nodes.Review), ApproveNodeKey: pg.Text(d.Nodes.Approve),
		})
		return e
	})
	return deliverable(row), err
}

func (s *Store) InsertSection(ctx context.Context, sec authoring.Section) (authoring.Section, error) {
	p := sqlcgen.InsertSectionParams{
		ID: sec.ID, TenantID: sec.TenantID, DeliverableID: sec.DeliverableID, TenderID: sec.TenderID,
		Position: int32(sec.Position), Title: sec.Title, SkeletonEntryKey: pg.Text(sec.EntryKey), //nolint:gosec // a skeleton position
		Mandatory: sec.Mandatory, Tiers: tiers(sec.Tiers), DependsOnSectionIds: pg.UUIDs(sec.DependsOn),
	}
	if sec.Type != nil {
		p.SectionType = sqlcgen.NullSectionType{SectionType: sqlcgen.SectionType(*sec.Type), Valid: true}
	}
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertSection(ctx, p)
		return e
	})
	return section(row), err
}

func (s *Store) InsertQuestion(ctx context.Context, qu authoring.Question) error {
	plan, err := json.Marshal(qu.Plan)
	if err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.InsertParticipationQuestion(ctx, sqlcgen.InsertParticipationQuestionParams{
			ID: qu.ID, TenantID: qu.TenantID, TenderID: qu.TenderID, StageID: qu.StageID, PackageID: pg.UUID(qu.PackageID),
			DeliverableKey: qu.DeliverableKey, DepartmentID: qu.DepartmentID, NodeKey: qu.NodeKey,
			ProfileVersion: qu.ProfileVersion, Plan: plan,
		})
	})
}

func (s *Store) LockOpenDeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error) {
	var rows []sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.LockOpenDeliverablesOfStage(ctx, sqlcgen.LockOpenDeliverablesOfStageParams{TenantID: tenantID, StageID: stageID})
		return e
	})
	return mapAll(rows, deliverable), err
}

func (s *Store) ApprovedDeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error) {
	var rows []sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.LockApprovedDeliverablesOfStage(ctx, sqlcgen.LockApprovedDeliverablesOfStageParams{TenantID: tenantID, StageID: stageID})
		return e
	})
	return mapAll(rows, deliverable), err
}

func (s *Store) DeliverableByID(ctx context.Context, tenantID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetDeliverableByID(ctx, sqlcgen.GetDeliverableByIDParams{TenantID: tenantID, ID: deliverableID})
		return e
	})
	return deliverable(row), err
}

func (s *Store) ClaimAlignment(ctx context.Context, batch int, lease time.Duration) ([]portauth.Ref, error) {
	var rows []sqlcgen.ClaimAlignmentDeliverablesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimAlignmentDeliverables(ctx, sqlcgen.ClaimAlignmentDeliverablesParams{
			Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // configured bounds
		})
		return e
	})
	out := make([]portauth.Ref, len(rows))
	for i, r := range rows {
		out[i] = portauth.Ref{TenantID: r.TenantID, ID: r.DeliverableID}
	}
	return out, err
}

func (s *Store) LockSections(ctx context.Context, tenantID, deliverableID uuid.UUID) ([]authoring.Section, error) {
	var rows []sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.LockSectionsOfDeliverable(ctx, sqlcgen.LockSectionsOfDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID})
		return e
	})
	return mapAll(rows, section), err
}

func (s *Store) MoveDeliverable(ctx context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.MoveDeliverable(ctx, sqlcgen.MoveDeliverableParams{
			NewState: sqlcgen.DeliverableState(to), TenantID: d.TenantID, DeliverableID: d.ID, RecordVersion: d.RecordVersion,
		})
		return e
	})
	return deliverable(row), err
}

func (s *Store) StartRound(ctx context.Context, d authoring.Deliverable, stageID uuid.UUID, nodes authoring.NodeKeys) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.StartDeliverableRound(ctx, sqlcgen.StartDeliverableRoundParams{
			StageID: stageID, PrepareNodeKey: pg.Text(nodes.Prepare), ReviewNodeKey: pg.Text(nodes.Review),
			ApproveNodeKey: pg.Text(nodes.Approve), TenantID: d.TenantID, TenderID: d.TenderID, DeliverableID: d.ID,
		})
		return e
	})
	return deliverable(row), err
}

func (s *Store) MoveSection(ctx context.Context, sec authoring.Section, to authoring.SectionState, tierReached authoring.Tier) (authoring.Section, error) {
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.MoveSection(ctx, sqlcgen.MoveSectionParams{
			NewState: sqlcgen.SectionState(to), NewTierReached: int16(tierReached), TenantID: sec.TenantID, SectionID: sec.ID,
			RecordVersion: sec.RecordVersion,
		})
		return e
	})
	return section(row), err
}

func (s *Store) SetProfileVersion(ctx context.Context, d authoring.Deliverable, version string, eligibility authoring.Eligibility) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetDeliverableProfileVersion(ctx, sqlcgen.SetDeliverableProfileVersionParams{
			ProfileVersion: version, Eligibility: sqlcgen.Eligibility(eligibility), TenantID: d.TenantID, DeliverableID: d.ID,
			RecordVersion: d.RecordVersion,
		})
		return e
	})
	return deliverable(row), err
}

func (s *Store) Assign(ctx context.Context, d authoring.Deliverable) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.AssignDeliverable(ctx, sqlcgen.AssignDeliverableParams{
			OwnerUserID: pg.UUID(d.OwnerUserID), DueAt: pg.Timestamp(d.DueAt), TenantID: d.TenantID, DeliverableID: d.ID,
			RecordVersion: d.RecordVersion,
		})
		return e
	})
	return deliverable(row), err
}

func (s *Store) OpenTendersOwnedIn(ctx context.Context, tenantID, ownerID uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ListOpenTendersOwnedIn(ctx, sqlcgen.ListOpenTendersOwnedInParams{TenantID: tenantID, OwnerUserID: ownerID})
		return e
	})
	return ids, err
}

func (s *Store) ClearOwner(ctx context.Context, tenantID, tenderID, ownerID uuid.UUID) ([]authoring.Deliverable, error) {
	var rows []sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClearDeliverableOwner(ctx, sqlcgen.ClearDeliverableOwnerParams{TenantID: tenantID, TenderID: tenderID, OwnerUserID: ownerID})
		return e
	})
	return mapAll(rows, deliverable), err
}

func (s *Store) UpdateSectionFromProfile(ctx context.Context, sec authoring.Section, current int64) (authoring.Section, error) {
	p := sqlcgen.UpdateSectionFromProfileParams{
		Title: sec.Title, Mandatory: sec.Mandatory, Tiers: tiers(sec.Tiers), NewState: sqlcgen.SectionState(sec.State),
		NewTierReached: int16(sec.TierReached), TenantID: sec.TenantID, SectionID: sec.ID, RecordVersion: current,
	}
	if sec.Type != nil {
		p.SectionType = sqlcgen.NullSectionType{SectionType: sqlcgen.SectionType(*sec.Type), Valid: true}
	}
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateSectionFromProfile(ctx, p)
		return e
	})
	return section(row), err
}

func (s *Store) StageWorkflow(ctx context.Context, tenantID, stageID uuid.UUID) (uuid.UUID, uuid.UUID, *uuid.UUID, error) {
	var row sqlcgen.GetStageWorkflowRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStageWorkflow(ctx, sqlcgen.GetStageWorkflowParams{TenantID: tenantID, StageID: stageID})
		return e
	})
	return row.WorkflowID, row.WorkflowVersionID, pg.FromUUID(row.WorkflowInstanceID), err
}

func (s *Store) DeleteDrafts(ctx context.Context, tenantID, deliverableID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.DeleteDraftsOfDeliverable(ctx, sqlcgen.DeleteDraftsOfDeliverableParams{Tenant: tenantID, Deliverable: deliverableID})
		return e
	})
}

func deliverable(r sqlcgen.Deliverable) authoring.Deliverable {
	return authoring.Deliverable{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, StageID: r.StageID, PackageID: pg.FromUUID(r.PackageID),
		Key: r.DeliverableKey, Title: r.Title, SkeletonKey: pg.FromText(r.SkeletonKey), ProfileVersion: r.ProfileVersion,
		Eligibility: authoring.Eligibility(r.Eligibility), NativeFile: r.NativeFile, OwningDepartmentID: r.OwningDepartmentID,
		ContributingDepartments: r.ContributingDepartmentIds,
		Nodes: authoring.NodeKeys{
			Prepare: pg.FromText(r.PrepareNodeKey), Review: pg.FromText(r.ReviewNodeKey), Approve: pg.FromText(r.ApproveNodeKey),
		},
		State: authoring.DeliverableState(r.State), OwnerUserID: pg.FromUUID(r.OwnerUserID), DueAt: pg.FromTimestamp(r.DueAt),
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func section(r sqlcgen.Section) authoring.Section {
	s := authoring.Section{
		ID: r.ID, TenantID: r.TenantID, DeliverableID: r.DeliverableID, TenderID: r.TenderID, Position: int(r.Position),
		Title: r.Title, EntryKey: pg.FromText(r.SkeletonEntryKey), Mandatory: r.Mandatory, State: authoring.SectionState(r.State),
		TierReached: authoring.Tier(r.TierReached), CurrentContentVersionID: pg.FromUUID(r.CurrentContentVersionID),
		DependsOn: r.DependsOnSectionIds, RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	for _, t := range r.Tiers {
		s.Tiers = append(s.Tiers, authoring.Tier(t))
	}
	if r.SectionType.Valid {
		t := authoring.SectionType(r.SectionType.SectionType)
		s.Type = &t
	}
	return s
}

func tiers(ts []authoring.Tier) []int16 {
	out := make([]int16, 0, len(ts))
	for _, t := range ts {
		out = append(out, int16(t))
	}
	return out
}

func mapAll[R, T any](rows []R, f func(R) T) []T {
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		out = append(out, f(r))
	}
	return out
}
