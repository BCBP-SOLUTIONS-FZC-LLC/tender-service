// Package authoring is the service layer of the Authoring and Review module (LLD §7.3).
package authoring

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Stages creates the Deliverables of a starting Stage and abandons those of an ended one (§7.3.2, §7.3.31).
type Stages struct {
	store     portauth.Store
	tenders   portlc.TenderAccess
	evidence  port.EvidenceLog
	outbox    port.Outbox
	artifacts portauth.Artifacts
	now       func() time.Time
	newID     func() uuid.UUID
}

var _ portauth.StageDeliverables = (*Stages)(nil)

func NewStages(store portauth.Store, tenders portlc.TenderAccess, log port.EvidenceLog, out port.Outbox) *Stages {
	return &Stages{store: store, tenders: tenders, evidence: log, outbox: out, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// WithArtifacts names the sealing module that voids an abandoned Deliverable's rendered artifact (§7.3.31 step 3).
func (s *Stages) WithArtifacts(a portauth.Artifacts) *Stages {
	s.artifacts = a
	return s
}

func (s *Stages) Created(ctx context.Context, in portauth.StageStart) error {
	if len(in.Reopen) > 0 {
		return s.newRound(ctx, in)
	}
	var last int64
	for _, plan := range in.Set.Deliverables {
		_, seq, err := s.create(ctx, in.Actor, in.TraceID, in.TenantID, in.TenderID, in.StageID, in.PackageID, in.ProfileVersion, plan)
		if err != nil {
			return err
		}
		last = seq
	}
	for _, q := range in.Set.Questions {
		err := s.store.InsertQuestion(ctx, authoring.Question{
			ID: s.newID(), TenantID: in.TenantID, TenderID: in.TenderID, StageID: in.StageID, PackageID: in.PackageID,
			DeliverableKey: q.Key, DepartmentID: q.Department, NodeKey: q.NodeKey, ProfileVersion: in.ProfileVersion, Plan: q.Plan,
		})
		if err != nil {
			return err
		}
	}
	if len(in.Set.Deliverables) == 0 {
		return nil
	}
	return s.departmentsChanged(ctx, in.TenantID, in.TenderID, last)
}

// create inserts one Deliverable in Not started with its Sections, appends DeliverableMoved and enqueues
// TenderDeliverableChanged (§7.3.2 steps 3 to 5).
func (s *Stages) create(ctx context.Context, actor evidence.Actor, trace string, tenantID, tenderID, stageID uuid.UUID,
	packageID *uuid.UUID, profileVersion string, plan authoring.Plan,
) (authoring.Deliverable, int64, error) {
	d, err := s.store.InsertDeliverable(ctx, authoring.Deliverable{
		ID: s.newID(), TenantID: tenantID, TenderID: tenderID, StageID: stageID, PackageID: packageID, Key: plan.Key,
		Title: plan.Title, SkeletonKey: plan.SkeletonKey, ProfileVersion: profileVersion, Eligibility: plan.Eligibility,
		NativeFile: plan.NativeFile, OwningDepartmentID: plan.Owning, ContributingDepartments: plan.Contributing,
		Nodes: plan.Nodes.Keys(),
	})
	if err != nil {
		return d, 0, err
	}
	ids := make(map[string]uuid.UUID, len(plan.Sections))
	for _, sp := range plan.Sections {
		if sp.EntryKey != nil {
			ids[*sp.EntryKey] = s.newID()
		}
	}
	for _, sp := range plan.Sections {
		id := s.newID()
		if sp.EntryKey != nil {
			id = ids[*sp.EntryKey]
		}
		var deps []uuid.UUID
		for _, k := range sp.Dependencies {
			if dep, ok := ids[k]; ok && dep != id {
				deps = append(deps, dep)
			}
		}
		_, err := s.store.InsertSection(ctx, authoring.Section{
			ID: id, TenantID: tenantID, DeliverableID: d.ID, TenderID: tenderID, Position: sp.Position, Title: sp.Title,
			EntryKey: sp.EntryKey, Type: sp.Type, Mandatory: sp.Mandatory, Tiers: sp.Tiers, DependsOn: deps,
		})
		if err != nil {
			return d, 0, err
		}
	}
	seq, err := s.moved(ctx, actor, trace, d, nil, authoring.CauseCreated, nil, nil)
	return d, seq, err
}

// newRound takes each reopened Deliverable into the new Stage with the node keys of its plan in the Stage's set
// (§7.3.30). The working departments do not change, so no TenderDepartmentsChanged is enqueued.
func (s *Stages) newRound(ctx context.Context, in portauth.StageStart) error {
	reopen := slices.Clone(in.Reopen)
	slices.SortFunc(reopen, func(a, b portauth.Reopened) int {
		return strings.Compare(a.DeliverableID.String(), b.DeliverableID.String())
	})
	for _, r := range reopen {
		i := slices.IndexFunc(in.Set.Deliverables, func(p authoring.Plan) bool { return p.Key == r.Key })
		if i < 0 {
			return errcode.New(errcode.WorkflowBindingInvalid, "the reopened Deliverable has no node in the new Stage's workflow")
		}
		d, err := s.store.LockDeliverable(ctx, in.TenantID, in.TenderID, r.DeliverableID)
		if err != nil {
			return err
		}
		if d.State != authoring.DeliverableApproved {
			return errcode.New(errcode.DecisionReferenceInvalid, "a reopened Deliverable is no longer Approved")
		}
		sections, err := s.store.LockSections(ctx, in.TenantID, d.ID)
		if err != nil {
			return err
		}
		var moved []uuid.UUID
		for _, sec := range sections {
			if sec.State != authoring.SectionApproved {
				continue
			}
			if _, err := s.store.MoveSection(ctx, sec, authoring.SectionDrafting, 0); err != nil {
				return err
			}
			moved = append(moved, sec.ID)
		}
		after, err := s.store.StartRound(ctx, d, in.StageID, in.Set.Deliverables[i].Nodes.Keys())
		if err != nil {
			return err
		}
		from := d.State
		if _, err := s.moved(ctx, in.Actor, in.TraceID, after, &from, authoring.CauseNewRound, moved, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Stages) Ended(ctx context.Context, in portauth.StageEnd) error {
	open, err := s.store.LockOpenDeliverablesOfStage(ctx, in.TenantID, in.StageID)
	if err != nil || len(open) == 0 {
		return err
	}
	hash := evidence.HashText(in.Cause)
	var last int64
	for _, d := range open {
		after, moved, err := abandonRows(ctx, s.store, d)
		if err != nil {
			return err
		}
		if err := s.cancelStartingRun(ctx, in, d); err != nil {
			return err
		}
		voided := false
		if s.artifacts != nil {
			voidedID, err := s.artifacts.Void(ctx, d.TenantID, d.TenderID, d.ID, authoring.CauseStageEnd, in.Actor, in.TraceID)
			if err != nil {
				return err
			}
			voided = voidedID != uuid.Nil
		}
		seq, err := s.moved(ctx, in.Actor, in.TraceID, after, &d.State, authoring.CauseStageEnd, moved, &hash)
		if err != nil {
			return err
		}
		last = seq
		err = s.outbox.Enqueue(ctx, s.event(after.TenantID, after.TenderID, authoring.EventDeliverableAbandoned, map[string]any{
			"tender_id": after.TenderID, "deliverable_id": after.ID, "stage_id": after.StageID,
			"owning_department_id": after.OwningDepartmentID, "abandoned_by": in.Actor.SubjectID, "section_count": len(moved),
			"artifact_voided": voided, "reason_hash": hash, "cause": "stage_ended", "chain_seq": seq,
			"occurred_at": s.now().UTC().Format(time.RFC3339Nano),
		}))
		if err != nil {
			return err
		}
	}
	return s.departmentsChanged(ctx, in.TenantID, in.TenderID, last)
}

// cancelStartingRun ends the Deliverable's live run in Starting as cancelled with no call; a started run is
// cancelled by the reconciliation job (§2.15.6).
func (s *Stages) cancelStartingRun(ctx context.Context, in portauth.StageEnd, d authoring.Deliverable) error {
	r, err := s.store.LiveRun(ctx, d.TenantID, d.ID)
	if errors.Is(err, authoring.ErrNotFound) || (err == nil && r.GenerationID != nil) {
		return nil
	}
	if err != nil {
		return err
	}
	ended, err := s.store.EndStartingRun(ctx, r, s.now(), authoring.EndCancelled)
	if errors.Is(err, authoring.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return runEnded(ctx, s.evidence, s.newID(), s.now(), in.Actor, in.TraceID, d.TenderID, ended, authoring.EndCancelled, sourcePerson)
}

// abandonRows moves a locked Deliverable and its Sections that are not Abandoned to Abandoned and deletes the
// Sections' drafts (§7.3.13 steps 4 and 5). It returns the Sections it moved.
func abandonRows(ctx context.Context, store portauth.Store, d authoring.Deliverable) (authoring.Deliverable, []uuid.UUID, error) {
	sections, err := store.LockSections(ctx, d.TenantID, d.ID)
	if err != nil {
		return d, nil, err
	}
	var moved []uuid.UUID
	for _, sec := range sections {
		if sec.State == authoring.SectionAbandoned {
			continue
		}
		if _, err := store.MoveSection(ctx, sec, authoring.SectionAbandoned, sec.TierReached); err != nil {
			return d, nil, err
		}
		moved = append(moved, sec.ID)
	}
	if err := store.DeleteDrafts(ctx, d.TenantID, d.ID); err != nil {
		return d, nil, err
	}
	after, err := store.MoveDeliverable(ctx, d, authoring.DeliverableAbandoned)
	return after, moved, err
}

// moved appends DeliverableMoved and enqueues TenderDeliverableChanged beside it (§6.2.3.16).
func (s *Stages) moved(ctx context.Context, actor evidence.Actor, trace string, d authoring.Deliverable,
	from *authoring.DeliverableState, cause string, sections []uuid.UUID, reasonHash *string,
) (int64, error) {
	now := s.now()
	e, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: d.TenantID, ChainKey: d.TenderID, OccurredAt: now, EntryType: authoring.EntryDeliverableMoved,
		Actor: actor, Payload: authoring.MovedFacts(d, from, cause, sections, reasonHash), TraceID: trace,
	})
	if err != nil {
		return 0, err
	}
	return e.Seq, s.outbox.Enqueue(ctx, s.event(d.TenantID, d.TenderID, authoring.EventDeliverableChanged, authoring.ChangedEvent(d, e.Seq, now)))
}

func (s *Stages) departmentsChanged(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error {
	payload, err := s.tenders.DepartmentsChanged(ctx, tenantID, tenderID, chainSeq)
	if err != nil {
		return err
	}
	return s.outbox.Enqueue(ctx, s.event(tenantID, tenderID, lifecycle.EventDepartmentsChanged, payload))
}

func (s *Stages) event(tenantID, tenderID uuid.UUID, typ string, payload map[string]any) port.Event {
	return port.Event{Type: typ, TenantID: tenantID, OrderingKey: tenderID, Subject: tenderID.String(), Payload: payload}
}

// OnTenderClosed ends the Tender's Automation runs in Starting as cancelled in the closing transaction. A started run
// is cancelled by the reconciliation job (§6.2.3.14, §7.3.26 item 6).
func (s *Stages) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	runs, err := s.store.EndStartingRuns(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if _, err := s.evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: t.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: entryRunEnded,
			Actor: evidence.JobActor("tender_closed"), Payload: map[string]any{"run_id": r.ID, "end_reason": authoring.EndCancelled, "source": "closure"},
		}); err != nil {
			return err
		}
	}
	return nil
}
