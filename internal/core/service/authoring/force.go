package authoring

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// Kinds of ReviewForced (§7.3.27).
const (
	KindForceBack       = "force_back"
	KindReopen          = "reopen"
	KindEngineInitiated = "engine_initiated"

	// pendingReopening is the result type of a claimed reopening, which the stale-lease sweep does not list.
	pendingReopening = "reopening"
)

// Forced is a Deliverable after a force route or an abandon, with the Section moves.
type Forced struct {
	Moved
	Moves []authoring.SectionMove
}

// admin loads the Deliverable for a Tender Admin's workflow route on a Tender neither closed nor On hold.
func (a *Authoring) admin(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return authoring.Deliverable{}, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return authoring.Deliverable{}, err
	}
	if err := workflowOpen(t); err != nil {
		return authoring.Deliverable{}, err
	}
	return a.deliverable(ctx, id.TenantID, tenderID, deliverableID)
}

func (a *Authoring) instance(ctx context.Context, id identity.Identity, d authoring.Deliverable) (portlc.InstanceView, error) {
	_, _, instance, err := a.d.Store.StageWorkflow(ctx, id.TenantID, d.StageID)
	if err != nil {
		return portlc.InstanceView{}, err
	}
	if instance == nil {
		return portlc.InstanceView{}, errcode.New(errcode.WorkflowStepConflict, "the Stage has no workflow instance")
	}
	v, err := a.d.Steps.InstanceView(ctx, id, *instance)
	if err != nil {
		return v, stepError(err)
	}
	return v, nil
}

// movedView reads the instance until arrived holds of it: the engine answers a force-back, a deferral or a profile
// move's force-back 202 and applies it in steps, so a read between the steps shows the old nodes, or none, and the
// version another branch of a parallel Stage raised (§16.2.1). At the bound an instance that changed in no way answers
// WORKFLOW_ENGINE_UNAVAILABLE and the retry with the same key repeats the read (§7.3.1 rule 9); one that changed without
// the arrival goes on with the last read, which the caller answers as misaligned. A repeat after the lease reads until
// the arrival as well, since the earlier attempt's signal may have been applied meanwhile; before is the instance as read
// before the signal, and a zero record version in it compares the nodes only.
func (a *Authoring) movedView(ctx context.Context, id identity.Identity, instanceID uuid.UUID, before portlc.InstanceView, arrived func(portlc.InstanceView) bool, repeat bool) (portlc.InstanceView, error) {
	var after portlc.InstanceView
	changed := false
	got, err := a.d.Writes.ReadBack(ctx, func(ctx context.Context) (bool, error) {
		var err error
		after, err = a.d.Steps.InstanceView(ctx, id, instanceID)
		if err != nil {
			return false, err
		}
		changed = changed || before.RecordVersion != 0 && after.RecordVersion != before.RecordVersion || !sameNodes(after.LiveNodes, before.LiveNodes)
		return arrived(after), nil
	})
	if err != nil {
		return after, stepError(err)
	}
	if !got && !changed && !repeat {
		return after, errcode.New(errcode.WorkflowEngineUnavailable, "the engine has not moved the instance")
	}
	return after, nil
}

func sameNodes(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// liveTier is the highest tier of the Deliverable whose node is live, or 0.
func liveTier(d authoring.Deliverable, live []string) authoring.Tier { return d.Nodes.HeldTier(live) }

// stepUnmoved reports whether a repeat of a lapsed request may send its workflow step again: the workflow shows the
// Deliverable's own step, or none for an Approved one. No step otherwise is a move still being applied (§7.3.1 rule 9).
func stepUnmoved(d authoring.Deliverable, was authoring.Tier) bool {
	if was == 0 {
		return d.State == authoring.DeliverableApproved
	}
	return authoring.LandingState(was) == d.State
}

// ForceBack moves the workflow one completed step back and aligns the Deliverable and its Sections; Reopen does the
// same from Approved, repeating the step until the prepare node is live (§7.3.12).
func (a *Authoring) ForceBack(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, reason string, recordVersion int64, reopen bool) (Forced, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		return a.forcedReplay(ctx, id, tenderID, res, err)
	}
	d, err := a.admin(ctx, id, tenderID, deliverableID)
	if err != nil {
		return Forced{}, false, err
	}
	allowed := []authoring.DeliverableState{authoring.DeliverableInReview, authoring.DeliverableAwaitingApproval, authoring.DeliverableApproved}
	if reopen {
		allowed = []authoring.DeliverableState{authoring.DeliverableApproved}
	}
	// The events of a reopening's earlier calls can move the Deliverable before its repeat arrives (§7.3.12 step 1).
	repeated := false
	if reopen && (d.State == authoring.DeliverableInReview || d.State == authoring.DeliverableAwaitingApproval) {
		claimed, lapsed, err := a.d.Writes.LapsedActsOn(ctx, id.TenantID, key, pendingReopening)
		if err != nil {
			return Forced{}, false, err
		}
		repeated = lapsed && claimed == d.ID
	}
	if !repeated && !slices.Contains(allowed, d.State) {
		return Forced{}, false, errcode.New(errcode.DeliverableStateConflict, "")
	}
	if d.RecordVersion != recordVersion && (!repeated || d.RecordVersion < recordVersion) {
		return Forced{}, false, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	view, err := a.instance(ctx, id, d)
	if err != nil {
		return Forced{}, false, err
	}
	seen, err := allSections(ctx, a.d.Reads, id.TenantID, d.ID)
	if err != nil {
		return Forced{}, false, err
	}
	entryID := a.newID()
	text, err := write.EntryText(ctx, a.d.Crypto, id, entryID, map[string]string{"reason": reason})
	if err != nil {
		return Forced{}, false, err
	}
	kind := KindForceBack
	if reopen {
		kind = KindReopen
	}
	// A reopening names its Deliverable at its claim, so its repeat is known after the lease.
	var claim *write.Pending
	if reopen {
		claim = &write.Pending{Type: pendingReopening, ID: d.ID}
	}
	var held authoring.Tier
	var out Forced
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   a.d.Lease,
		Pending: claim,
		Call: func(ctx context.Context, repeat bool) error {
			if reopen {
				var err error
				held, err = a.stepBackToPrepare(ctx, id, d, view, key.Value, repeat)
				return err
			}
			was := liveTier(d, view.LiveNodes)
			send := !repeat || stepUnmoved(d, was)
			if send {
				if err := a.d.Steps.ForceBack(ctx, id, view, "force-back-"+view.ID.String()+"-"+key.Value); err != nil {
					return stepError(err)
				}
			}
			after, err := a.movedView(ctx, id, view.ID, view, func(v portlc.InstanceView) bool {
				now := liveTier(d, v.LiveNodes)
				return now != 0 && (!send || now != was)
			}, !send)
			if err != nil {
				return err
			}
			held = liveTier(d, after.LiveNodes)
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if reopen && held != authoring.TierPrepare {
				// A repeat can find the Deliverable at the live step already, moved there by the engine's event.
				if held != 0 && authoring.LegalLanding(d.State, authoring.LandingState(held)) {
					if _, err := a.align(ctx, id, d, recordVersion, held, kind, entryID, text, seen); err != nil {
						return idempotency.Result{}, err
					}
				}
				return a.unaligned(ctx, id, d, held, errcode.ReopenNotPossible)
			}
			if held == 0 || !authoring.LegalLanding(d.State, authoring.LandingState(held)) {
				return a.unaligned(ctx, id, d, held, errcode.DeliverableStepMisaligned)
			}
			var err error
			out, err = a.align(ctx, id, d, recordVersion, held, kind, entryID, text, seen)
			var m *misalignedError
			if errors.As(err, &m) {
				return a.unaligned(ctx, id, m.locked, held, errcode.DeliverableStepMisaligned)
			}
			return idempotency.Result{Status: 200, Type: movedResultType(out.ArtifactVoided), ID: d.ID}, err
		},
	})
	if err != nil {
		return Forced{}, replayed, err
	}
	if replayed || res.Status != 200 {
		return a.forcedReplay(ctx, id, tenderID, res, nil)
	}
	return out, false, nil
}

// stepBackToPrepare forces the workflow back until the prepare node of the Deliverable is live and answers the tier live
// at the end; another tier means the workflow moved and the reopening cannot finish (§7.3.12 step 5). Each tier is forced
// from once, because the engine answers a key it has seen without moving again. An error leaves the key for a retry,
// which goes on from the step the engine then shows.
func (a *Authoring) stepBackToPrepare(ctx context.Context, id identity.Identity, d authoring.Deliverable, view portlc.InstanceView,
	key string, repeat bool,
) (authoring.Tier, error) {
	held := liveTier(d, view.LiveNodes)
	forced := map[authoring.Tier]bool{}
	for held != authoring.TierPrepare && !forced[held] {
		forced[held] = true
		if err := a.d.Steps.ForceBack(ctx, id, view, fmt.Sprintf("force-back-%s-%s-%d", view.ID, key, held)); err != nil {
			err = reopenError(err)
			// A node of the Deliverable live before the call means an earlier call moved the workflow.
			if held != 0 && refusedByEngine(err) {
				return held, nil
			}
			return held, err
		}
		from := held
		// An earlier attempt's call that left no step of the Deliverable live is answered again without a move.
		after, err := a.movedView(ctx, id, view.ID, view, func(v portlc.InstanceView) bool {
			now := liveTier(d, v.LiveNodes)
			return now != 0 && now != from
		}, repeat && from == 0)
		if err != nil {
			return held, err
		}
		view, held = after, liveTier(d, after.LiveNodes)
	}
	return held, nil
}

// refusedByEngine is true when the engine answered a force-back and did not take it; a key still in flight is no answer.
func refusedByEngine(err error) bool {
	e, ok := errcode.As(err)
	return ok && e.Code != errcode.IdempotencyKeyInFlight && write.Refused(err)
}

// reopenError maps the engine's refusal of the force-back of a reopening: only the two answers that name no branch to go
// back to are REOPEN_NOT_POSSIBLE; every other failure is mapped as a step action's (§16.2.1).
func reopenError(err error) error {
	var e *portlc.EngineError
	if errors.As(err, &e) && (e.Code == "FORCE_BACK_NO_SAVED_BRANCH" || e.Code == "TARGET_NODE_NOT_FOUND") {
		return errcode.Wrap(errcode.ReopenNotPossible, "", err)
	}
	return stepError(err)
}

// misalignedError carries the Deliverable as locked when its state allows no landing at the held step.
type misalignedError struct{ locked authoring.Deliverable }

func (*misalignedError) Error() string { return "the locked Deliverable cannot land at the held step" }

// movedResultType is the stored type of a completed move; the replay reads from it whether the move voided an artifact.
func movedResultType(artifactVoided bool) string {
	if artifactVoided {
		return resultDeliverableVoided
	}
	return resultDeliverable
}

// unaligned stores the refusal as the key's answer with a force_back_unaligned record (§7.3.12 steps 4 and 5).
func (a *Authoring) unaligned(ctx context.Context, id identity.Identity, d authoring.Deliverable, held authoring.Tier, refusal errcode.Code,
) (idempotency.Result, error) {
	err := a.d.Failures.Record(ctx, portlc.TerminalFailure{
		ID: a.newID(), TenantID: id.TenantID, TenderID: &d.TenderID, Operation: OpForceBackUnaligned, SubjectID: &d.ID,
		Inputs: map[string]any{"deliverable_id": d.ID, "state": string(d.State), "held_tier": int(held)}, Attempts: 1,
		ErrorCode: refusal.Name(), At: a.now(),
	})
	return idempotency.Result{Status: 409, Type: resultRefusal + refusal.Name(), ID: d.ID}, err
}

func (a *Authoring) forcedReplay(ctx context.Context, id identity.Identity, tenderID uuid.UUID, res idempotency.Result, err error) (Forced, bool, error) {
	if err != nil {
		return Forced{}, false, err
	}
	if code, ok := cutRefusal(res.Type); ok {
		c, _ := errcode.Lookup(code)
		return Forced{}, true, errcode.New(c, "")
	}
	d, err := a.deliverable(ctx, id.TenantID, tenderID, res.ID)
	return Forced{Moved: Moved{Deliverable: d, ArtifactVoided: res.Type == resultDeliverableVoided || res.ArtifactID != uuid.Nil}}, true, err
}

// align moves the Deliverable to the state of the held step and each Section to the tier below it, voids a rendered
// artifact and appends ReviewForced with DeliverableMoved (§7.3.12 steps 6 to 8). The engine's event for the same move can
// commit first and has then moved the Deliverable and its Sections; a request whose Deliverable differs from the one it
// read only by standing in the derived state skips the moves that are done, appends its own ReviewForced and answers the
// moves computed from the Sections it read before the call, seen (§7.3.12 steps 6 and 9). The events of a reopening's
// earlier calls can have moved it part of the way, and the request moves it on from there.
func (a *Authoring) align(ctx context.Context, id identity.Identity, d authoring.Deliverable, recordVersion int64, held authoring.Tier,
	kind string, entryID uuid.UUID, text *evidence.Text, seen []authoring.Section,
) (Forced, error) {
	actor := person(id)
	// An engine-initiated alignment follows a move the engine has made, whatever the Tender's state.
	if kind == KindEngineInitiated {
		if _, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID); err != nil {
			return Forced{}, err
		}
	} else if err := a.lockWorkable(ctx, id.TenantID, d.TenderID); err != nil {
		return Forced{}, err
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return Forced{}, err
	}
	to := authoring.LandingState(held)
	raced, partWay := false, false
	if kind != KindEngineInitiated && locked.RecordVersion != recordVersion {
		raced = seen != nil && locked.State == to && d.State != to
		partWay = kind == KindReopen && authoring.LegalLanding(locked.State, to) &&
			(locked.State == authoring.DeliverableAwaitingApproval || locked.State == authoring.DeliverableInReview)
		if !raced && !partWay {
			return Forced{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", locked.RecordVersion)
		}
	}
	if !raced && !authoring.LegalLanding(locked.State, to) {
		return Forced{}, errcode.Wrap(errcode.DeliverableStepMisaligned, "", &misalignedError{locked: locked})
	}
	from := locked.State
	var moves []authoring.SectionMove
	if !raced {
		sections, err := a.d.Store.LockSections(ctx, id.TenantID, d.ID)
		if err != nil {
			return Forced{}, err
		}
		moves = authoring.AlignSections(sections, held)
		if err := a.applyMoves(ctx, sections, moves); err != nil {
			return Forced{}, err
		}
	}
	if raced || partWay {
		from, moves = d.State, authoring.AlignSections(seen, held)
	}
	voidedID, err := a.d.Artifacts.Void(ctx, id.TenantID, d.TenderID, d.ID, kind, actor, id.RequestID)
	if err != nil {
		return Forced{}, err
	}
	payload := map[string]any{
		"deliverable_id": d.ID, "kind": kind, "from_state": string(from), "to_state": string(to), "moves": moveFacts(moves),
	}
	if text != nil {
		payload["reason_hash"] = text.SHA256
	}
	if _, err := a.d.Evidence.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: id.TenantID, ChainKey: d.TenderID, OccurredAt: a.now(), EntryType: authoring.EntryReviewForced,
		Actor: actor, Payload: payload, TraceID: id.RequestID, Text: text,
	}); err != nil {
		return Forced{}, err
	}
	cause := authoring.CauseForcedBack
	if kind == KindReopen {
		cause = authoring.CauseReopened
	}
	if raced {
		return Forced{Moved: Moved{Deliverable: locked, ArtifactVoided: voidedID != uuid.Nil}, Moves: moves}, nil
	}
	after, err := a.moveDeliverable(ctx, id, locked, to, cause, sectionIDs(moves))
	return Forced{Moved: Moved{Deliverable: after, ArtifactVoided: voidedID != uuid.Nil}, Moves: moves}, err
}

func (a *Authoring) applyMoves(ctx context.Context, sections []authoring.Section, moves []authoring.SectionMove) error {
	for _, m := range moves {
		i := slices.IndexFunc(sections, func(s authoring.Section) bool { return s.ID == m.SectionID })
		if i < 0 {
			continue
		}
		if _, err := a.d.Store.MoveSection(ctx, sections[i], m.To, m.TierReached); err != nil {
			return err
		}
	}
	return nil
}

func moveFacts(moves []authoring.SectionMove) []any {
	out := make([]any, 0, len(moves))
	for _, m := range moves {
		f := map[string]any{"section_id": m.SectionID.String(), "to_state": string(m.To), "tier_reached": int(m.TierReached)}
		if m.From != nil {
			f["from_state"] = string(*m.From)
		}
		if m.Action != "" && m.Action != "reset" {
			f["action"] = m.Action
		}
		out = append(out, f)
	}
	return out
}

func sectionIDs(moves []authoring.SectionMove) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(moves))
	for _, m := range moves {
		if m.SectionID != uuid.Nil {
			out = append(out, m.SectionID)
		}
	}
	return out
}

// LiveNodes reads an instance as the service's system caller and returns its open tasks' nodes (§6.2.3.11).
func (a *Authoring) LiveNodes(ctx context.Context, tenantID, instanceID uuid.UUID) ([]string, error) {
	inst, err := a.d.Engine.Instance(ctx, tenantID, instanceID)
	return inst.LiveNodes, err
}

// AlignFromEngine applies the alignment of §7.3.12 step 9 to the Deliverables of a Stage whose instance the engine
// moved back, in the caller's transaction. A Deliverable already aligned changes nothing.
func (a *Authoring) AlignFromEngine(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, live []string, actor uuid.UUID) error {
	// The Tender is locked before its Deliverables (§10.2 rule 2).
	if _, err := a.d.Tenders.Lock(ctx, tenantID, tenderID); err != nil {
		return err
	}
	deliverables, err := a.d.Store.LockOpenDeliverablesOfStage(ctx, tenantID, stageID)
	if err != nil {
		return err
	}
	approved, err := a.d.Store.ApprovedDeliverablesOfStage(ctx, tenantID, stageID)
	if err != nil {
		return err
	}
	id := identity.Identity{TenantID: tenantID, UserID: actor, RequestID: "wf_workflow"}
	for _, d := range append(deliverables, approved...) {
		held := liveTier(d, live)
		if held == 0 || !authoring.LegalLanding(d.State, authoring.LandingState(held)) {
			continue
		}
		if _, err := a.align(ctx, id, d, 0, held, KindEngineInitiated, a.newID(), nil, nil); err != nil && !errors.Is(err, authoring.ErrNotFound) {
			return err
		}
	}
	return nil
}

const alignmentJob = "authoring_alignment"

// AlignmentPass compares each claimed Deliverable with the live step of its instance and aligns one whose live step is
// earlier than its state, as the engine-initiated alignment does (§7.3.26 item 7).
func (a *Authoring) AlignmentPass(ctx context.Context, batch int, lease time.Duration) (int, error) {
	refs, err := a.d.Store.ClaimAlignment(ctx, batch, lease)
	if err != nil {
		return 0, err
	}
	aligned := 0
	for _, ref := range refs {
		ok, err := a.alignOne(ctx, ref)
		if err != nil {
			return aligned, err
		}
		if ok {
			aligned++
		}
	}
	return aligned, nil
}

func (a *Authoring) alignOne(ctx context.Context, ref portauth.Ref) (bool, error) {
	var d authoring.Deliverable
	var instance *uuid.UUID
	err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		if d, err = a.d.Store.DeliverableByID(ctx, ref.TenantID, ref.ID); err != nil {
			return err
		}
		_, _, instance, err = a.d.Store.StageWorkflow(ctx, ref.TenantID, d.StageID)
		return err
	})
	if err != nil || instance == nil {
		return false, err
	}
	live, err := a.LiveNodes(ctx, ref.TenantID, *instance)
	if err != nil {
		return false, nil //nolint:nilerr // an unreadable instance leaves the Deliverable for the next run
	}
	held := liveTier(d, live)
	if held == 0 || !authoring.LegalLanding(d.State, authoring.LandingState(held)) {
		return false, nil
	}
	id := identity.Identity{TenantID: ref.TenantID, RequestID: alignmentJob}
	aligned := false
	err = a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		aligned = false
		if _, err := a.d.Tenders.Lock(ctx, ref.TenantID, d.TenderID); err != nil {
			return err
		}
		locked, err := a.d.Store.LockDeliverable(ctx, ref.TenantID, d.TenderID, d.ID)
		// The live step answers the Deliverable as it was read; one changed since is compared again by the next run.
		if err != nil || locked.RecordVersion != d.RecordVersion {
			return err
		}
		_, err = a.align(ctx, id, d, 0, held, KindEngineInitiated, a.newID(), nil, nil)
		aligned = err == nil
		return err
	})
	return aligned && err == nil, err
}
