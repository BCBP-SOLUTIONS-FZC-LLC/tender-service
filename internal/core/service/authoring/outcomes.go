package authoring

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// ReturnedSection is a further Section returned with the same step (§7.3.9 step 1).
type ReturnedSection struct {
	SectionID        uuid.UUID
	ContentVersionID uuid.UUID
	Comments         []CommentInput
}

type OutcomeInput struct {
	Tier                 authoring.Tier
	Approve              bool
	ContentVersionID     uuid.UUID
	SectionRecordVersion int64
	Comments             []CommentInput
	AdditionalReturns    []ReturnedSection
}

type OutcomeResult struct {
	Outcomes         []authoring.ReviewOutcome
	Sections         []authoring.Section
	DeliverableState authoring.DeliverableState
	StepAction       string
	ArtifactID       *uuid.UUID
}

// reviewed is one Section an outcome names, checked before the transaction.
type reviewed struct {
	section  authoring.Section
	version  uuid.UUID
	comments []sealedComment
}

// RecordOutcome records an approve or a return at tier 2, or a return at tier 3 (§7.3.9).
func (a *Authoring) RecordOutcome(ctx context.Context, id identity.Identity, key *write.Key, tenderID, sectionID uuid.UUID, in OutcomeInput) (OutcomeResult, bool, error) {
	if in.Tier == authoring.TierApprove && in.Approve {
		return OutcomeResult{}, false, errcode.New(errcode.TierThreeApproveNotAllowed, "")
	}
	if !in.Approve && (len(in.Comments) == 0 || slices.ContainsFunc(in.AdditionalReturns, func(r ReturnedSection) bool { return len(r.Comments) == 0 })) {
		return OutcomeResult{}, false, errcode.New(errcode.ReturnCommentRequired, "")
	}
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return OutcomeResult{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return OutcomeResult{}, false, err
		}
		d, err := a.sectionDeliverable(ctx, id.TenantID, tenderID, sectionID)
		if err != nil {
			return OutcomeResult{}, true, err
		}
		named := []uuid.UUID{sectionID}
		for _, r := range in.AdditionalReturns {
			named = append(named, r.SectionID)
		}
		return a.outcomeAnswer(ctx, id, d, named, OutcomeResult{}, res, true, nil)
	}
	need := access.LevelEdit
	if in.Tier == authoring.TierApprove {
		need = access.LevelApprove
	}
	tg, err := a.target(ctx, id, tenderID, sectionID, need)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	if !tg.section.Declares(in.Tier) {
		return OutcomeResult{}, false, errcode.New(errcode.TierNotDeclared, "")
	}
	if err := workflowOpen(tg.tender); err != nil {
		return OutcomeResult{}, false, err
	}
	d := tg.deliverable
	if in.Tier == authoring.TierApprove && id.LevelIn(d.OwningDepartmentID) < identity.LevelApprover {
		return OutcomeResult{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	steps, err := a.steps(ctx, id, d)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	claimed := ResultStepCompletion
	if !in.Approve {
		claimed = ResultStepDeferral
	}
	step, held, err := a.heldStep(ctx, id, key, d, in.Tier, steps, claimed)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	if !held {
		return OutcomeResult{}, false, errcode.New(errcode.NotStepHolder, "")
	}
	wantState := authoring.DeliverableInReview
	if in.Tier == authoring.TierApprove {
		wantState = authoring.DeliverableAwaitingApproval
	}
	if d.State != wantState {
		return OutcomeResult{}, false, errcode.New(errcode.SectionStateConflict, "")
	}
	targets, err := a.reviewed(ctx, id, tg, in)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	recipients := a.recipients(ctx, id, tg.tender, d, steps)
	if !in.Approve {
		return a.returnWork(ctx, id, key, d, step, in, targets, recipients)
	}
	pending, err := a.d.Store.PendingReview(ctx, id.TenantID, d.ID, sectionID)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	if pending > 0 {
		var out OutcomeResult
		res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			var err error
			out, err = a.approve(ctx, id, d, in, targets[0], recipients, nil, nil)
			return storedOutcome(out), err
		})
		if !errors.Is(err, errLastApprove) {
			return a.outcomeAnswer(ctx, id, d, []uuid.UUID{sectionID}, out, res, replayed, err)
		}
	}
	return a.completeReview(ctx, id, key, d, step, in, targets[0], recipients)
}

// reviewed checks each Section the outcome names and seals its comments (§7.3.9 steps 4 to 7).
func (a *Authoring) reviewed(ctx context.Context, id identity.Identity, tg target, in OutcomeInput) ([]reviewed, error) {
	all := []ReturnedSection{{SectionID: tg.section.ID, ContentVersionID: in.ContentVersionID, Comments: in.Comments}}
	all = append(all, in.AdditionalReturns...)
	rule, err := a.d.Reads.TwoPersonRule(ctx, id.TenantID)
	if err != nil {
		return nil, err
	}
	out := make([]reviewed, 0, len(all))
	named := map[uuid.UUID]bool{}
	for _, r := range all {
		if named[r.SectionID] {
			return nil, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "additional_returns", Message: "names a Section once"})
		}
		named[r.SectionID] = true
		s := tg.section
		if r.SectionID != s.ID {
			s, err = a.d.Reads.Section(ctx, id.TenantID, tg.tender.ID, r.SectionID)
			if errors.Is(err, authoring.ErrNotFound) || (err == nil && s.DeliverableID != tg.deliverable.ID) {
				return nil, errcode.New(errcode.SectionNotFound, "")
			}
			if err != nil {
				return nil, err
			}
		}
		if err := reviewable(s, in.Tier); err != nil {
			return nil, err
		}
		if s.CurrentContentVersionID == nil || *s.CurrentContentVersionID != r.ContentVersionID {
			return nil, errcode.New(errcode.ContentVersionNotCurrent, "")
		}
		if in.Approve {
			if err := a.requireCleanFiles(ctx, id.TenantID, tg.deliverable, s); err != nil {
				return nil, err
			}
			has, err := a.d.Store.HasApprove(ctx, id.TenantID, r.ContentVersionID, in.Tier)
			if err != nil {
				return nil, err
			}
			if has {
				return nil, errcode.New(errcode.OutcomeAlreadyRecorded, "")
			}
		}
		if rule {
			earlier, err := a.d.Reads.EarlierActors(ctx, id.TenantID, s.ID, in.Tier)
			if err != nil {
				return nil, err
			}
			if slices.Contains(earlier, id.UserID) {
				return nil, errcode.New(errcode.TwoPersonRuleViolation, "")
			}
		}
		if r.SectionID == tg.section.ID && in.SectionRecordVersion != 0 && s.RecordVersion != in.SectionRecordVersion {
			return nil, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", s.RecordVersion)
		}
		comments, err := a.sealComments(ctx, id.TenantID, r.Comments)
		if err != nil {
			return nil, err
		}
		out = append(out, reviewed{section: s, version: r.ContentVersionID, comments: comments})
	}
	return out, nil
}

// reviewable is the Section's precondition for an outcome at the tier (§7.3.9 step 5).
func reviewable(s authoring.Section, tier authoring.Tier) error {
	if s.State != authoring.SectionInReview || !s.Declares(tier) {
		return errcode.New(errcode.SectionStateConflict, "")
	}
	below := authoring.TierPrepare
	for _, t := range s.Tiers {
		if t < tier && t > below {
			below = t
		}
	}
	if s.TierReached != below {
		return errcode.New(errcode.SectionStateConflict, "")
	}
	return nil
}

// errLastApprove is the answer of a plain approve that finds, under the Deliverable lock, no other Section waiting for
// review: the request runs again as the approve that completes the step.
var errLastApprove = errors.New("no other Section is waiting for review")

// approve records a tier 2 approve and the Section's move; with a target state it also moves the Deliverable after
// the completed review step (§7.3.9 steps 9 and 13).
func (a *Authoring) approve(ctx context.Context, id identity.Identity, d authoring.Deliverable, in OutcomeInput, r reviewed,
	recipients []map[string]any, target *authoring.DeliverableState, rendered *portauth.Rendered,
) (OutcomeResult, error) {
	if _, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID); err != nil {
		return OutcomeResult{}, err
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return OutcomeResult{}, err
	}
	sec, err := a.lockReviewed(ctx, id, d, r.section.ID, in.SectionRecordVersion, in.Tier)
	if err != nil {
		return OutcomeResult{}, err
	}
	if err := a.requireCleanFiles(ctx, id.TenantID, locked, sec); err != nil {
		return OutcomeResult{}, err
	}
	if target == nil {
		pending, err := a.d.Store.PendingReview(ctx, id.TenantID, d.ID, sec.ID)
		if err != nil {
			return OutcomeResult{}, err
		}
		if pending == 0 {
			return OutcomeResult{}, errLastApprove
		}
	}
	o, err := a.insertOutcome(ctx, id, sec, r.version, in.Tier, true, nil)
	if err != nil {
		return OutcomeResult{}, err
	}
	commentIDs, err := a.insertComments(ctx, id, d.TenderID, o, r.comments)
	if err != nil {
		return OutcomeResult{}, err
	}
	state := authoring.SectionInReview
	if sec.Highest() == in.Tier {
		state = authoring.SectionApproved
	}
	if sec, err = a.d.Store.MoveSection(ctx, sec, state, in.Tier); err != nil {
		return OutcomeResult{}, err
	}
	seq, err := a.append(ctx, id, d.TenderID, authoring.EntryReviewRecorded, authoring.ReviewedFacts(o, commentIDs, sec))
	if err != nil {
		return OutcomeResult{}, err
	}
	err = a.enqueue(ctx, id.TenantID, d.TenderID, authoring.EventSectionReviewed, map[string]any{
		"tender_id": d.TenderID, "deliverable_id": d.ID, "section_id": sec.ID, "content_version_id": o.ContentVersionID,
		"outcome_id": o.ID, "tier": int(o.Tier), "reviewer_id": id.UserID, "tier_reached": int(sec.TierReached),
		"section_state": string(sec.State), "comment_ids": authoring.IDStrings(commentIDs), "recipients": recipients, "occurred_at": a.at(), "chain_seq": seq,
	})
	if err != nil {
		return OutcomeResult{}, err
	}
	out := OutcomeResult{Outcomes: []authoring.ReviewOutcome{o}, Sections: []authoring.Section{sec}, DeliverableState: locked.State, StepAction: StepNone}
	if target == nil {
		return out, nil
	}
	if rendered != nil {
		artifact, err := a.d.Artifacts.Record(ctx, id.TenantID, d.TenderID, d.ID, *rendered, person(id), id.RequestID)
		if err != nil {
			return OutcomeResult{}, err
		}
		out.ArtifactID = &artifact
	}
	moved, err := a.moveDeliverable(ctx, id, locked, *target, authoring.CauseReviewCompleted, []uuid.UUID{sec.ID})
	out.DeliverableState, out.StepAction = moved.State, StepCompleted
	return out, err
}

func (a *Authoring) lockReviewed(ctx context.Context, id identity.Identity, d authoring.Deliverable, sectionID uuid.UUID, recordVersion int64, tier authoring.Tier) (authoring.Section, error) {
	sec, err := a.d.Store.LockSection(ctx, id.TenantID, d.TenderID, sectionID)
	if err != nil {
		return sec, err
	}
	if recordVersion != 0 && sec.RecordVersion != recordVersion {
		return sec, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", sec.RecordVersion)
	}
	return sec, reviewable(sec, tier)
}

func (a *Authoring) insertOutcome(ctx context.Context, id identity.Identity, sec authoring.Section, version uuid.UUID, tier authoring.Tier,
	approved bool, target *string,
) (authoring.ReviewOutcome, error) {
	o, err := a.d.Store.InsertOutcome(ctx, authoring.ReviewOutcome{
		ID: a.newID(), TenantID: id.TenantID, SectionID: sec.ID, ContentVersionID: version, Tier: tier, Approved: approved,
		ActorID: id.UserID, ReturnTargetNodeKey: target,
	})
	if errors.Is(err, authoring.ErrTwoPersonRule) {
		return o, errcode.New(errcode.TwoPersonRuleViolation, "")
	}
	return o, err
}

// completeReview renders the artifact when an approve node follows, completes the review step and records the last
// tier 2 approve with the Deliverable's move (§7.3.9 steps 11 to 14).
func (a *Authoring) completeReview(ctx context.Context, id identity.Identity, key *write.Key, d authoring.Deliverable, step portlc.Step,
	in OutcomeInput, r reviewed, recipients []map[string]any,
) (OutcomeResult, bool, error) {
	target := reviewedTarget(d)
	var rendered *portauth.Rendered
	if target == authoring.DeliverableAwaitingApproval {
		var err error
		if rendered, err = a.render(ctx, id, d); err != nil {
			return OutcomeResult{}, false, err
		}
	}
	claim, err := a.claimOf(ctx, ResultStepCompletion, id, key, d, step, planOf(nodeOfLanding(d, target), recipients, r))
	if err != nil {
		return OutcomeResult{}, false, err
	}
	var out OutcomeResult
	called := false
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   a.d.Lease,
		Pending: claim,
		Call: func(ctx context.Context, repeat bool) error {
			err := a.completeStep(ctx, id, step, "reviewed", repeat)
			called = err == nil
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			var err error
			out, err = a.approve(ctx, id, d, in, r, recipients, &target, rendered)
			return storedOutcome(out), err
		},
	})
	if err != nil && called {
		return OutcomeResult{}, false, a.unapplied(ctx, id, OpStepCompletionUnapplied, key, d, step, planOf(nodeOfLanding(d, target), recipients, r), err)
	}
	return a.outcomeAnswer(ctx, id, d, []uuid.UUID{r.section.ID}, out, res, replayed, err)
}

// returnTarget is the node a return at the tier goes back to and the state the Deliverable takes there (§7.3.9 step 15).
func returnTarget(d authoring.Deliverable, tier authoring.Tier) (string, authoring.DeliverableState) {
	if tier == authoring.TierApprove && d.Nodes.Review != nil {
		return *d.Nodes.Review, authoring.DeliverableInReview
	}
	return *d.Nodes.Prepare, authoring.DeliverableInPreparation
}

// returnWork defers the current task, requires the target node live, and records one return per Section with the
// Deliverable's move back (§7.3.9 steps 15 to 22).
func (a *Authoring) returnWork(ctx context.Context, id identity.Identity, key *write.Key, d authoring.Deliverable, step portlc.Step,
	in OutcomeInput, targets []reviewed, recipients []map[string]any,
) (OutcomeResult, bool, error) {
	node, back := returnTarget(d, in.Tier)
	instance, err := a.d.Reads.StageInstance(ctx, id.TenantID, d.StageID)
	if err != nil {
		return OutcomeResult{}, false, err
	}
	if instance == nil {
		return OutcomeResult{}, false, errcode.New(errcode.NotStepHolder, "")
	}
	claim, err := a.claimOf(ctx, ResultStepDeferral, id, key, d, step, planOf(node, recipients, targets...))
	if err != nil {
		return OutcomeResult{}, false, err
	}
	var out OutcomeResult
	misaligned, called := false, false
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   a.d.Lease,
		Pending: claim,
		Call: func(ctx context.Context, repeat bool) error {
			task, send := portlc.Task{ID: step.ID, RecordVersion: step.RecordVersion}, true
			if repeat {
				var err error
				if task, send, err = a.takenOver(ctx, id, step, portlc.Task.DeferredBy); err != nil {
					return err
				}
			}
			if send {
				if err := a.d.Steps.DeferTask(ctx, id, task, firstLine(in.Comments), "defer-"+step.ID.String()+"-"+id.UserID.String()); err != nil {
					return stepError(err)
				}
			}
			view, err := a.movedView(ctx, id, *instance, portlc.InstanceView{LiveNodes: []string{step.NodeKey}}, func(v portlc.InstanceView) bool {
				return slices.Contains(v.LiveNodes, node)
			}, !send)
			if err != nil {
				return err
			}
			called = true
			misaligned = !slices.Contains(view.LiveNodes, node)
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if misaligned {
				err := a.d.Failures.Record(ctx, portlc.TerminalFailure{
					ID: a.newID(), TenantID: id.TenantID, TenderID: &d.TenderID, Operation: OpForceBackUnaligned, SubjectID: &d.ID,
					Inputs:   map[string]any{"deliverable_id": d.ID, "target_node_key": node, "task_id": step.ID},
					Attempts: 1, ErrorCode: errcode.DeliverableStepMisaligned.Name(), At: a.now(),
				})
				return idempotency.Result{Status: 409, Type: resultRefusal + errcode.DeliverableStepMisaligned.Name(), ID: d.ID}, err
			}
			var err error
			out, err = a.returned(ctx, id, d, in, targets, node, back, recipients)
			return storedOutcome(out), err
		},
	})
	if err != nil && called {
		return OutcomeResult{}, false, a.unapplied(ctx, id, OpStepDeferralUnapplied, key, d, step, planOf(node, recipients, targets...), err)
	}
	named := make([]uuid.UUID, len(targets))
	for i, t := range targets {
		named[i] = t.section.ID
	}
	return a.outcomeAnswer(ctx, id, d, named, out, res, replayed, err)
}

func (a *Authoring) returned(ctx context.Context, id identity.Identity, d authoring.Deliverable, in OutcomeInput, targets []reviewed,
	node string, back authoring.DeliverableState, recipients []map[string]any,
) (OutcomeResult, error) {
	if _, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID); err != nil {
		return OutcomeResult{}, err
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return OutcomeResult{}, err
	}
	named := targets[0].section.ID
	targets = slices.Clone(targets)
	slices.SortFunc(targets, func(x, y reviewed) int { return x.section.Position - y.section.Position })
	out := OutcomeResult{StepAction: StepDeferred}
	var moved []uuid.UUID
	for _, r := range targets {
		rv := int64(0)
		if r.section.ID == named {
			rv = in.SectionRecordVersion
		}
		sec, err := a.lockReviewed(ctx, id, d, r.section.ID, rv, in.Tier)
		if err != nil {
			return OutcomeResult{}, err
		}
		o, err := a.insertOutcome(ctx, id, sec, r.version, in.Tier, false, &node)
		if err != nil {
			return OutcomeResult{}, err
		}
		commentIDs, err := a.insertComments(ctx, id, d.TenderID, o, r.comments)
		if err != nil {
			return OutcomeResult{}, err
		}
		if sec, err = a.d.Store.MoveSection(ctx, sec, authoring.SectionDrafting, 0); err != nil {
			return OutcomeResult{}, err
		}
		seq, err := a.append(ctx, id, d.TenderID, authoring.EntryReviewRecorded, authoring.ReviewedFacts(o, commentIDs, sec))
		if err != nil {
			return OutcomeResult{}, err
		}
		err = a.enqueue(ctx, id.TenantID, d.TenderID, authoring.EventSectionReturned, map[string]any{
			"tender_id": d.TenderID, "deliverable_id": d.ID, "section_id": sec.ID, "content_version_id": o.ContentVersionID,
			"outcome_id": o.ID, "tier": int(o.Tier), "returned_by": id.UserID, "return_target_node_key": node,
			"tier_reached": int(sec.TierReached), "section_state": string(sec.State), "comment_count": len(commentIDs),
			"recipients": recipients, "occurred_at": a.at(), "chain_seq": seq,
		})
		if err != nil {
			return OutcomeResult{}, err
		}
		out.Outcomes, out.Sections, moved = append(out.Outcomes, o), append(out.Sections, sec), append(moved, sec.ID)
	}
	if _, err := a.d.Artifacts.Void(ctx, id.TenantID, d.TenderID, d.ID, authoring.CauseReturned, person(id), id.RequestID); err != nil {
		return OutcomeResult{}, err
	}
	after, err := a.moveDeliverable(ctx, id, locked, back, authoring.CauseReturned, moved)
	out.DeliverableState = after.State
	return out, err
}

// outcomeAnswer turns a stored refusal back into its error and re-reads a replayed outcome's Section and Deliverable.
func (a *Authoring) outcomeAnswer(ctx context.Context, id identity.Identity, d authoring.Deliverable, sectionIDs []uuid.UUID, out OutcomeResult,
	res idempotency.Result, replayed bool, err error,
) (OutcomeResult, bool, error) {
	if err != nil {
		return OutcomeResult{}, replayed, err
	}
	if code, ok := cutRefusal(res.Type); ok {
		c, _ := errcode.Lookup(code)
		return OutcomeResult{}, replayed, errcode.New(c, "")
	}
	answer := out
	if replayed {
		if answer, err = a.replayedOutcome(ctx, id, d, sectionIDs, res); err != nil {
			return OutcomeResult{}, true, err
		}
	}
	if answer.Outcomes, err = withWaiverReasons(ctx, a.d.Reads, a.d.Crypto, id.TenantID, answer.Outcomes); err != nil {
		return OutcomeResult{}, replayed, err
	}
	return answer, replayed, nil
}

func (a *Authoring) sectionDeliverable(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Deliverable, error) {
	s, err := a.d.Reads.Section(ctx, tenantID, tenderID, sectionID)
	if err != nil {
		return authoring.Deliverable{}, err
	}
	return a.d.Reads.Deliverable(ctx, tenantID, tenderID, s.DeliverableID)
}

// cutRefusal reads a refusal stored as a key's answer.
func cutRefusal(resultType string) (string, bool) {
	return strings.CutPrefix(resultType, resultRefusal)
}

// storedOutcome is the answer kept under a key: the first outcome, the artifact it rendered, and the step action in
// the result type, because a replay re-reads the outcomes and cannot derive them (§10.3).
func storedOutcome(out OutcomeResult) idempotency.Result {
	id, artifact := uuid.Nil, uuid.Nil
	if len(out.Outcomes) > 0 {
		id = out.Outcomes[0].ID
	}
	if out.ArtifactID != nil {
		artifact = *out.ArtifactID
	}
	return idempotency.Result{Status: 200, Type: resultOutcome + ":" + out.StepAction, ID: id, ArtifactID: artifact}
}

// replayWindow bounds the outcomes read per Section to find the ones a replayed request recorded.
const replayWindow = 50

// replayedOutcome answers a replayed outcome as the first request did: the outcomes it recorded, which share the
// first outcome's transaction time and actor, the Sections it named in their order, and its step action.
func (a *Authoring) replayedOutcome(ctx context.Context, id identity.Identity, d authoring.Deliverable, sectionIDs []uuid.UUID, res idempotency.Result) (OutcomeResult, error) {
	first, err := a.d.Store.OutcomeRow(ctx, id.TenantID, res.ID)
	if err != nil {
		return OutcomeResult{}, err
	}
	out := OutcomeResult{StepAction: StepNone}
	if res.ArtifactID != uuid.Nil {
		out.ArtifactID = &res.ArtifactID
	}
	if action, ok := strings.CutPrefix(res.Type, resultOutcome+":"); ok {
		out.StepAction = action
	}
	for _, sid := range sectionIDs {
		s, err := a.d.Reads.Section(ctx, id.TenantID, d.TenderID, sid)
		if err != nil {
			return OutcomeResult{}, err
		}
		out.Sections = append(out.Sections, s)
	}
	slices.SortFunc(out.Sections, func(x, y authoring.Section) int { return x.Position - y.Position })
	for _, s := range out.Sections {
		recorded, err := a.d.Reads.Outcomes(ctx, id.TenantID, s.ID, replayWindow)
		if err != nil {
			return OutcomeResult{}, err
		}
		if i := slices.IndexFunc(recorded, func(o authoring.ReviewOutcome) bool {
			return o.ID == first.ID || (o.CreatedAt.Equal(first.CreatedAt) && o.ActorID == first.ActorID)
		}); i >= 0 {
			out.Outcomes = append(out.Outcomes, recorded[i])
		}
	}
	now, err := a.d.Reads.Deliverable(ctx, id.TenantID, d.TenderID, d.ID)
	out.DeliverableState = now.State
	return out, err
}
