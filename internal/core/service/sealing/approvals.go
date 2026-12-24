package sealing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// approvalAttempts bounds the repeats of an approval whose open slots changed after it signed (§7.4.6 step 10).
const approvalAttempts = 3

// errSlotsChanged rolls an approval back to repeat it from the read of the decision.
var errSlotsChanged = errors.New("sealing: the open slots changed since the approval read them")

// approval is a slot ready to fill, and for the last open slot what sealing the decision needs.
type approval struct {
	d          sealing.Decision
	slot       sealing.Slot
	open       int
	last       bool
	risk       *sealing.RiskRef
	limit      *int
	validUntil *time.Time
	// holders are the users a restricted Tender's events name, read before the transaction (§6.2.3.1).
	holders []uuid.UUID
	// deadline and round are a revised offer's new submission deadline and the service start of its new round.
	deadline *time.Time
	round    *portlc.ServicePlan
}

// Approve fills one open slot the caller matches. The approval that fills the last open slot signs the decision with
// every approval in it, seals it and applies its effects (§7.4.6).
func (s *Decisions) Approve(ctx context.Context, id identity.Identity, key *write.Key, tenderID, decisionID uuid.UUID, slotID *uuid.UUID,
	recordVersion int64,
) (Decision, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Decision{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	authTime, err := time.Parse(time.RFC3339, id.AuthTime)
	if err != nil {
		return Decision{}, false, errcode.New(errcode.FreshAuthenticationRequired, "")
	}
	authTime = micro(authTime)
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelApprove, true)
	if err != nil {
		return Decision{}, false, err
	}
	holders := s.d.Tenders.Holders(ctx, t, id.UserID)
	for range approvalAttempts {
		a, err := s.prepareApproval(ctx, id, tenderID, decisionID, slotID, recordVersion, authTime)
		if err != nil {
			return Decision{}, false, err
		}
		a.holders = holders
		var seal sealing.Seal
		res, replayed, err := s.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
			Lease:        s.d.Lease,
			Serializable: a.last && a.d.Kind == sealing.KindBid,
			Release:      func(err error) bool { return errors.Is(err, errSlotsChanged) || write.Refused(err) },
			Call: func(ctx context.Context, _ bool) error {
				if !a.last {
					return nil
				}
				var err error
				seal, err = s.d.Sealer.Record(ctx, id.TenantID, CanonicalRecord(a.d, a.risk))
				return err
			},
			Effect: func(ctx context.Context) (idempotency.Result, error) { return s.commitApproval(ctx, id, a, seal) },
		})
		if errors.Is(err, errSlotsChanged) {
			continue
		}
		if err != nil {
			return Decision{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		if err == nil && !replayed && a.last {
			s.sealedTrigger(ctx, got.Decision)
		}
		if err == nil && !replayed && a.last && s.completeStep(ctx, got.Decision) {
			got, err = s.Get(ctx, id, tenderID, res.ID)
		}
		return got, replayed, err
	}
	return Decision{}, false, errcode.New(errcode.OptimisticLockConflict, "")
}

// prepareApproval reads the decision and picks the slot (§7.4.6 steps 3 to 8). For the last open slot it reads what
// the seal and the effects need, and the decision it returns carries the filled slot.
func (s *Decisions) prepareApproval(ctx context.Context, id identity.Identity, tenderID, decisionID uuid.UUID, slotID *uuid.UUID,
	recordVersion int64, authTime time.Time,
) (approval, error) {
	d, err := s.d.Store.Decision(ctx, id.TenantID, decisionID)
	switch {
	case errors.Is(err, sealing.ErrNotFound) || (err == nil && d.TenderID != tenderID):
		return approval{}, errcode.New(errcode.DecisionNotFound, "")
	case err != nil:
		return approval{}, err
	case d.State != sealing.DecisionAwaiting:
		return approval{}, errcode.New(errcode.DecisionNotAwaitingApproval, "")
	case d.RecordVersion != recordVersion:
		return approval{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	idx, err := pickSlot(d, id, slotID)
	if err != nil {
		return approval{}, err
	}
	a := approval{d: d}
	for _, sl := range d.Slots {
		if sl.Open() {
			a.open++
		}
	}
	a.last = a.open == 1
	at := micro(s.now())
	slot := d.Slots[idx]
	slot.ApprovedBy, slot.ApprovedAt, slot.AuthTime = &id.UserID, &at, &authTime
	if slices.ContainsFunc(d.Slots, func(sl sealing.Slot) bool { return sl.ApprovedBy != nil && *sl.ApprovedBy == id.UserID }) {
		if err := s.allowRepeatApprover(ctx, id.TenantID); err != nil {
			return approval{}, err
		}
		slot.Warnings = append(slot.Warnings, sealing.WarnSamePersonMultipleSlots)
	}
	if d.AccountableID == id.UserID {
		slot.Warnings = append(slot.Warnings, sealing.WarnApproverIsDecider)
	}
	a.slot = slot
	a.d.Slots = slices.Clone(d.Slots)
	a.d.Slots[idx] = slot
	if !a.last {
		return a, nil
	}
	return a, s.prepareSeal(ctx, id, &a)
}

// allowRepeatApprover refuses a person who already filled another slot unless the tenant's single senior approver
// setting is on (§7.4.6 step 7).
func (s *Decisions) allowRepeatApprover(ctx context.Context, tenantID uuid.UUID) error {
	settings, err := s.d.Store.LimitSettings(ctx, tenantID)
	if err != nil {
		return err
	}
	if !settings.SingleSeniorApprover {
		return errcode.New(errcode.ApproverAlreadyActed, "")
	}
	return nil
}

// pickSlot finds the named slot, or the open slot with the lowest id the caller matches (§7.4.6 steps 5 and 6).
func pickSlot(d sealing.Decision, id identity.Identity, slotID *uuid.UUID) (int, error) {
	ranks := map[uuid.UUID]int{}
	for dept, level := range id.Departments {
		ranks[dept] = int(level)
	}
	best := -1
	for i, sl := range d.Slots {
		if slotID != nil {
			if sl.ID != *slotID {
				continue
			}
			if !sl.Matches(id.Roles, ranks) {
				return 0, errcode.New(errcode.NotAnApprover, "")
			}
			if !sl.Open() {
				return 0, errcode.New(errcode.ApprovalSlotFilled, "")
			}
			return i, nil
		}
		if sl.Open() && sl.Matches(id.Roles, ranks) && (best < 0 || sl.ID.String() < d.Slots[best].ID.String()) {
			best = i
		}
	}
	if best < 0 {
		return 0, errcode.New(errcode.NotAnApprover, "")
	}
	return best, nil
}

// prepareSeal reads, for the approval that seals, the Tender's state, the Risk Profile version the decision cites,
// the entitlements of a bid and the validity end of an accepted extension (§7.4.6 step 8).
func (s *Decisions) prepareSeal(ctx context.Context, id identity.Identity, a *approval) error {
	t, err := s.d.Tenders.Load(ctx, id, a.d.TenderID, access.LevelApprove, false)
	if err != nil {
		return err
	}
	if err := stateRefusal(t, a.d.Kind); err != nil {
		return err
	}
	if err := s.d.Cited.CheckCitable(ctx, id.TenantID, citedDocuments(a.d.Inputs)); err != nil {
		return err
	}
	// The inputs name the version for every kind that cites one; the column only for bid and no-bid.
	if cited, ok := a.d.Inputs["risk_profile_id"]; ok {
		riskID, err := uuid.Parse(fmt.Sprint(cited))
		if err != nil {
			return err
		}
		ref, err := s.d.Store.RiskProfile(ctx, id.TenantID, a.d.TenderID, riskID)
		if err != nil {
			return err
		}
		a.risk = &ref
	}
	switch {
	case a.d.Kind == sealing.KindBid:
		if t.EstimatedValue == nil {
			return errcode.New(errcode.EstimateRequired, "")
		}
		ent, err := s.d.Entitlements.Get(ctx, id.TenantID)
		if err != nil {
			return err
		}
		if !ent.Active() {
			return errcode.New(errcode.TenantNotActive, "")
		}
		a.limit = ent.ConcurrentTenderLimit
	case a.d.Kind == sealing.KindValidityExtension && a.d.Outcome == "accept":
		req, err := s.d.Store.CurrentValidityRequest(ctx, id.TenantID, a.d.TenderID)
		if err != nil {
			return err
		}
		if req == nil || fmt.Sprint(a.d.Inputs["response_id"]) != req.ID.String() {
			return refInvalid("the response is no longer the current validity extension request")
		}
		end := time.Date(req.ValidUntil.Year(), req.ValidUntil.Month(), req.ValidUntil.Day(), 23, 59, 59, 0, time.UTC)
		a.validUntil = &end
	case a.d.Kind == sealing.KindRevisedOffer && a.d.Outcome == "make":
		return s.prepareRevision(ctx, id, t, a)
	}
	return nil
}

// prepareRevision repeats a revised offer's take-time checks for the approval that seals it, and plans the new round
// before the transaction (§7.4.6 step 8). A request, deadline or Deliverable that changed while the decision waited
// refuses the approval, and the author cancels the decision and takes a new one.
func (s *Decisions) prepareRevision(ctx context.Context, id identity.Identity, t lifecycle.Tender, a *approval) error {
	deadline, ids, err := revisionInputs(a.d.Inputs)
	if err != nil {
		return err
	}
	req, err := s.d.Store.CurrentRevisedOfferRequest(ctx, id.TenantID, t.ID)
	if err != nil {
		return err
	}
	if req == nil || fmt.Sprint(a.d.Inputs["response_id"]) != req.String() {
		return refInvalid("the response is no longer the current revised-offer request")
	}
	if !deadline.After(s.now()) {
		return refInvalid("the submission deadline has passed")
	}
	plan, err := s.planRevision(ctx, id, t, ids)
	if err != nil {
		return err
	}
	a.deadline, a.round = &deadline, &plan
	return nil
}

// revisionInputs reads the submission deadline and reopened Deliverables a revised offer stored at take.
func revisionInputs(inputs map[string]any) (time.Time, []uuid.UUID, error) {
	bad := errcode.New(errcode.InternalError, "a revised offer's stored inputs are unreadable")
	deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(inputs["submission_deadline"]))
	if err != nil {
		return time.Time{}, nil, bad
	}
	raw, ok := inputs["reopened_deliverable_ids"].([]any)
	if !ok || len(raw) == 0 {
		return time.Time{}, nil, bad
	}
	ids := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		did, err := uuid.Parse(fmt.Sprint(r))
		if err != nil {
			return time.Time{}, nil, bad
		}
		ids = append(ids, did)
	}
	return micro(deadline), ids, nil
}

// commitApproval runs §7.4.6 steps 9 to 13 under the Tender row lock, then the decision row lock.
func (s *Decisions) commitApproval(ctx context.Context, id identity.Identity, a approval, seal sealing.Seal) (idempotency.Result, error) {
	cur, err := s.d.Tenders.Lock(ctx, id.TenantID, a.d.TenderID)
	if err != nil {
		return idempotency.Result{}, err
	}
	d, err := s.d.Store.DecisionForUpdate(ctx, id.TenantID, a.d.ID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if d.State != sealing.DecisionAwaiting {
		return idempotency.Result{}, errcode.New(errcode.DecisionNotAwaitingApproval, "")
	}
	open := 0
	for _, sl := range d.Slots {
		if sl.Open() {
			open++
		} else if sl.ID == a.slot.ID {
			return idempotency.Result{}, errcode.New(errcode.ApprovalSlotFilled, "")
		}
	}
	if open != a.open {
		return idempotency.Result{}, errSlotsChanged
	}
	if a.last {
		if err := stateRefusal(cur, d.Kind); err != nil {
			return idempotency.Result{}, err
		}
		if d.Kind == sealing.KindBid && a.limit != nil {
			n, err := s.d.Moves.CountTowardLimit(ctx, id.TenantID)
			if err != nil {
				return idempotency.Result{}, err
			}
			if n >= *a.limit {
				return idempotency.Result{}, errcode.New(errcode.TenderLimitReached, "")
			}
		}
	}
	filled, err := s.d.Store.FillSlot(ctx, id.TenantID, d.ID, a.slot)
	if err != nil {
		return idempotency.Result{}, err
	}
	if !filled {
		return idempotency.Result{}, errcode.New(errcode.ApprovalSlotFilled, "")
	}
	facts := map[string]any{"decision_id": d.ID, "slot_id": a.slot.ID, "approver_id": id.UserID,
		"approved_at": a.slot.ApprovedAt.UTC().Format(time.RFC3339Nano), "auth_time": a.slot.AuthTime.UTC().Format(time.RFC3339Nano)}
	if len(a.slot.Warnings) > 0 {
		facts["warnings"] = a.slot.Warnings
	}
	if a.last {
		facts["canonical_hash"] = seal.Hash
	}
	e, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: d.TenderID, OccurredAt: s.now(), EntryType: sealing.EntryDecisionApprovalFilled,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	if err != nil {
		return idempotency.Result{}, err
	}
	result := idempotency.Result{Status: 200, Type: resultDecision, ID: d.ID}
	if !a.last {
		return result, nil
	}
	if err := s.d.Store.SealAwaiting(ctx, id.TenantID, d.ID, seal); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.applySelection(ctx, id, d, seal.SealedAt); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Moves.ApplyDecision(ctx, id, cur, portlc.DecisionMove{DecisionID: d.ID, Kind: string(d.Kind), Outcome: d.Outcome,
		OfferValidUntil: a.validUntil, PackageID: d.PackageID, SubmissionDeadline: a.deadline, ReasonCategory: inputReason(d.Inputs),
		Holders: a.holders}); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.requestBondExtensions(ctx, id, d, a.validUntil); err != nil {
		return idempotency.Result{}, err
	}
	if a.round != nil {
		if err := s.d.Starts.InsertService(ctx, id, d.TenderID, s.newID(), *a.round); err != nil {
			return idempotency.Result{}, err
		}
	}
	sealed, err := s.d.Store.Decision(ctx, id.TenantID, d.ID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.d.Cited.MarkCited(ctx, id.TenantID, sealed.TenderID, citedDocuments(sealed.Inputs)); err != nil {
		return idempotency.Result{}, err
	}
	return result, s.d.Outbox.Enqueue(ctx, recordedEvent(sealed, e.Seq, s.now(), recordedRecipients(sealed, cur.Restricted, a.holders, nil)))
}

// WaitingOnMe reads a page of the open slots the caller matches, keeping a restricted Tender's item only when the
// batch grant check gives the caller approve level. next is the last row read, so a page that lost rows to the check
// still advances (§7.4.8).
func (s *Decisions) WaitingOnMe(ctx context.Context, id identity.Identity, after *sealing.WaitingItem, limit int) (
	items []sealing.WaitingItem, next *sealing.WaitingItem, err error,
) {
	rows, err := s.d.Store.WaitingOnMe(ctx, id.TenantID, id.Roles, departmentNames(id), after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = &last
	}
	var pairs []port.GrantPair
	for _, r := range rows {
		if r.TenderRestricted {
			pairs = append(pairs, port.GrantPair{TenderID: r.TenderID, UserID: id.UserID})
		}
	}
	allowed := map[uuid.UUID]bool{}
	for start := 0; start < len(pairs); start += grantBatch {
		batch := pairs[start:min(start+grantBatch, len(pairs))]
		grants, err := s.d.Grants.BatchCheck(ctx, id.TenantID, batch)
		if err != nil {
			return nil, nil, errcode.Wrap(errcode.TenderACLUnavailable, "", err)
		}
		for i, g := range grants {
			if g.Allows(access.LevelApprove, s.now()) {
				allowed[batch[i].TenderID] = true
			}
		}
	}
	for _, r := range rows {
		if !r.TenderRestricted || allowed[r.TenderID] {
			items = append(items, r)
		}
	}
	return items, next, nil
}

// grantBatch is the most pairs one batch grant check carries (§7.4.8 step 3).
const grantBatch = 50

// CountWaitingOnMe counts the open slots the caller matches on Tenders that are not restricted (§7.4.8 step 7).
func (s *Decisions) CountWaitingOnMe(ctx context.Context, id identity.Identity) (int, error) {
	return s.d.Store.CountWaitingOnMe(ctx, id.TenantID, id.Roles, departmentNames(id))
}

func departmentNames(id identity.Identity) map[uuid.UUID]string {
	out := make(map[uuid.UUID]string, len(id.Departments))
	for dept, level := range id.Departments {
		out[dept] = level.String()
	}
	return out
}
