package authoring

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// newerVersion compares profile versions by the number they carry, as v7 against v12, and as text otherwise (TS-Q43).
func newerVersion(a, b string) int {
	na, ea := strconv.Atoi(strings.TrimPrefix(a, "v"))
	nb, eb := strconv.Atoi(strings.TrimPrefix(b, "v"))
	if ea == nil && eb == nil {
		return na - nb
	}
	return strings.Compare(a, b)
}

type profileTarget struct {
	plan        authoring.ProfilePlan
	eligibility authoring.Eligibility
	returns     bool
	// seen is the record version of each Section the plan was computed from.
	seen map[uuid.UUID]int64
}

// MoveProfile moves a Deliverable to a newer profile version and applies the Section moves (§7.3.14).
func (a *Authoring) MoveProfile(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, version, reason string, recordVersion int64) (Forced, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		return a.forcedReplay(ctx, id, tenderID, res, err)
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		return Forced{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return Forced{}, false, err
	}
	if err := open(t); err != nil {
		return Forced{}, false, err
	}
	d, err := a.deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return Forced{}, false, err
	}
	switch c := newerVersion(version, d.ProfileVersion); {
	case d.State == authoring.DeliverableAbandoned:
		return Forced{}, false, errcode.New(errcode.DeliverableAbandoned, "")
	case c == 0:
		return Forced{Moved: Moved{Deliverable: d}}, false, nil
	case c < 0:
		return Forced{}, false, errcode.New(errcode.ProfileVersionNotNewer, "")
	}
	if run, err := a.d.Reads.LiveRunID(ctx, id.TenantID, d.ID); err != nil {
		return Forced{}, false, err
	} else if run != nil {
		return Forced{}, false, errcode.New(errcode.ProfileMoveRefused, "").With("reason", "live_run")
	}
	pt, err := a.profileTarget(ctx, id, d, version)
	if err != nil {
		return Forced{}, false, err
	}
	if pt.returns && t.State == lifecycle.StateOnHold {
		return Forced{}, false, errcode.New(errcode.TenderOnHold, "")
	}
	if d.RecordVersion != recordVersion {
		return Forced{}, false, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", d.RecordVersion)
	}
	entryID := a.newID()
	text, err := write.EntryText(ctx, a.d.Crypto, id, entryID, map[string]string{"reason": reason})
	if err != nil {
		return Forced{}, false, err
	}
	var view portlc.InstanceView
	if pt.returns {
		if view, err = a.instance(ctx, id, d); err != nil {
			return Forced{}, false, err
		}
	}
	aligned := true
	var out Forced
	res, replayed, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: a.d.Lease,
		Call: func(ctx context.Context, repeat bool) error {
			if !pt.returns {
				return nil
			}
			send := !repeat || stepUnmoved(d, liveTier(d, view.LiveNodes))
			if send {
				if err := a.d.Steps.ForceBack(ctx, id, view, "profile-move-"+view.ID.String()+"-"+key.Value); err != nil {
					return stepError(err)
				}
			}
			after, err := a.movedView(ctx, id, view.ID, view, func(v portlc.InstanceView) bool {
				return slices.Contains(v.LiveNodes, *d.Nodes.Prepare)
			}, !send)
			if err != nil {
				return err
			}
			aligned = slices.Contains(after.LiveNodes, *d.Nodes.Prepare)
			return nil
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if !aligned {
				return idempotency.Result{Status: 409, Type: resultRefusal + errcode.DeliverableStepMisaligned.Name(), ID: d.ID}, nil
			}
			var err error
			out, err = a.moveProfile(ctx, id, d, recordVersion, version, pt, entryID, text)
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

// profileTarget reads the new version's skeleton and computes the Section moves without writing (§7.3.14 steps 4 to 7).
func (a *Authoring) profileTarget(ctx context.Context, id identity.Identity, d authoring.Deliverable, version string) (profileTarget, error) {
	prof, err := a.d.Profiles.Pinned(ctx, id.TenantID, version)
	if err != nil {
		return profileTarget{}, err
	}
	pt := profileTarget{eligibility: eligibilityIn(prof, d)}
	if d.SkeletonKey == nil {
		return pt, nil
	}
	skeleton, ok := prof.Skeleton(*d.SkeletonKey)
	if !ok {
		return profileTarget{}, errcode.New(errcode.ProfileSkeletonInvalid, "the version has no skeleton "+*d.SkeletonKey)
	}
	next, err := authoring.SkeletonSections(skeleton)
	if err != nil {
		return profileTarget{}, errcode.Wrap(errcode.ProfileSkeletonInvalid, "", err)
	}
	sections, err := allSections(ctx, a.d.Reads, id.TenantID, d.ID)
	if err != nil {
		return profileTarget{}, err
	}
	ids := make([]uuid.UUID, len(sections))
	pt.seen = make(map[uuid.UUID]int64, len(sections))
	for i, s := range sections {
		ids[i] = s.ID
		pt.seen[s.ID] = s.RecordVersion
	}
	drafts, err := a.d.Reads.SectionsWithDraft(ctx, id.TenantID, ids)
	if err != nil {
		return profileTarget{}, err
	}
	current := make([]authoring.ProfileSection, len(sections))
	for i, s := range sections {
		current[i] = authoring.ProfileSection{Section: s, Content: drafts[s.ID] || s.CurrentContentVersionID != nil}
	}
	if pt.plan, err = authoring.PlanProfileMove(current, next, d.Nodes); errors.Is(err, authoring.ErrMissingNodeKey) {
		return profileTarget{}, errcode.New(errcode.ProfileMoveRefused, "").With("reason", "missing_node_key")
	}
	inReviewOrLater := slices.Contains([]authoring.DeliverableState{authoring.DeliverableInReview, authoring.DeliverableAwaitingApproval,
		authoring.DeliverableApproved}, d.State)
	pastReview := d.State == authoring.DeliverableAwaitingApproval || d.State == authoring.DeliverableApproved
	pt.returns = (pt.plan.Drafting && inReviewOrLater) || (pt.plan.Reviewing && pastReview)
	return pt, err
}

// sectionsUnchanged reports whether the locked Sections are those the plan read, each at the record version it read. When
// the engine's event aligned the Deliverable first, a Section it returned to Drafting at tier 0 has a later version and
// is still the one the plan read (§7.3.12 step 9).
func sectionsUnchanged(locked []authoring.Section, seen map[uuid.UUID]int64, aligned bool) bool {
	return len(locked) == len(seen) && !slices.ContainsFunc(locked, func(s authoring.Section) bool {
		v, ok := seen[s.ID]
		if aligned && ok && s.State == authoring.SectionDrafting && s.TierReached == 0 {
			return false
		}
		return !ok || v != s.RecordVersion
	})
}

// eligibilityIn is the eligibility the version's Deliverable set gives the Deliverable's key.
func eligibilityIn(p profile.Profile, d authoring.Deliverable) authoring.Eligibility {
	if d.NativeFile {
		return authoring.NotGeneratable
	}
	if e, ok := authoring.EligibilityOf(p, d.Key); ok {
		return e
	}
	return d.Eligibility
}

func (a *Authoring) moveProfile(ctx context.Context, id identity.Identity, d authoring.Deliverable, recordVersion int64, version string,
	pt profileTarget, entryID uuid.UUID, text *evidence.Text,
) (Forced, error) {
	// The Tender may have closed or gone On hold while the engine was called (§7.3.14 step 1).
	t, err := a.d.Tenders.Lock(ctx, id.TenantID, d.TenderID)
	if err != nil {
		return Forced{}, err
	}
	if err := open(t); err != nil {
		return Forced{}, err
	}
	if pt.returns && t.State == lifecycle.StateOnHold {
		return Forced{}, errcode.New(errcode.TenderOnHold, "")
	}
	locked, err := a.d.Store.LockDeliverable(ctx, id.TenantID, d.TenderID, d.ID)
	if err != nil {
		return Forced{}, err
	}
	// The engine's event for the force-back can commit first and return the Deliverable to preparation itself; a version
	// that differs only so is not a conflict (§7.3.12 step 9, §7.3.14 step 8).
	aligned := false
	if locked.RecordVersion != recordVersion {
		if !pt.returns || locked.State != authoring.DeliverableInPreparation || d.State == authoring.DeliverableInPreparation {
			return Forced{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", locked.RecordVersion)
		}
		aligned = true
	}
	from, current := locked.ProfileVersion, locked.RecordVersion
	if locked, err = a.d.Store.SetProfileVersion(ctx, locked, version, pt.eligibility); err != nil {
		return Forced{}, err
	}
	sections, err := a.d.Store.LockSections(ctx, id.TenantID, d.ID)
	if err != nil {
		return Forced{}, err
	}
	if pt.seen != nil && !sectionsUnchanged(sections, pt.seen, aligned) {
		// The transaction rolls back, so the Deliverable keeps the version it was locked at.
		return Forced{}, staleAt(current)
	}
	moves := pt.plan.Moves
	maxPos := 0
	for _, s := range sections {
		maxPos = max(maxPos, s.Position)
	}
	for _, u := range pt.plan.Updates {
		i := slices.IndexFunc(sections, func(s authoring.Section) bool { return s.ID == u.ID })
		if i < 0 {
			continue
		}
		if _, err := a.d.Store.UpdateSectionFromProfile(ctx, u, sections[i].RecordVersion); err != nil {
			return Forced{}, err
		}
	}
	for _, m := range moves {
		if m.Action != "abandoned" {
			continue
		}
		i := slices.IndexFunc(sections, func(s authoring.Section) bool { return s.ID == m.SectionID })
		if _, err := a.d.Store.MoveSection(ctx, sections[i], authoring.SectionAbandoned, sections[i].TierReached); err != nil {
			return Forced{}, err
		}
	}
	for i, e := range pt.plan.Added {
		sec, err := a.d.Store.InsertSection(ctx, authoring.Section{
			ID: a.newID(), TenantID: id.TenantID, DeliverableID: d.ID, TenderID: d.TenderID, Position: maxPos + i + 1, Title: e.Title,
			EntryKey: e.EntryKey, Type: e.Type, Mandatory: e.Mandatory, Tiers: e.Tiers,
		})
		if err != nil {
			return Forced{}, err
		}
		for j := range moves {
			if moves[j].Action == "added" && moves[j].EntryKey != nil && *moves[j].EntryKey == *e.EntryKey {
				moves[j].SectionID = sec.ID
			}
		}
	}
	voidedID, err := a.d.Artifacts.Void(ctx, id.TenantID, d.TenderID, d.ID, authoring.CauseProfileMoved, person(id), id.RequestID)
	if err != nil {
		return Forced{}, err
	}
	if _, err := a.d.Evidence.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: id.TenantID, ChainKey: d.TenderID, OccurredAt: a.now(), EntryType: authoring.EntryProfileMoved,
		Actor: person(id), TraceID: id.RequestID, Text: text, Payload: map[string]any{
			"deliverable_id": d.ID, "from_profile_version": from, "to_profile_version": version, "moves": moveFacts(moves),
			"reason_hash": text.SHA256,
		},
	}); err != nil {
		return Forced{}, err
	}
	out := Forced{Moved: Moved{Deliverable: locked, ArtifactVoided: voidedID != uuid.Nil}, Moves: moves}
	if pt.returns && !aligned {
		out.Deliverable, err = a.moveDeliverable(ctx, id, locked, authoring.DeliverableInPreparation, authoring.CauseProfileMoved, sectionIDs(moves))
	}
	return out, err
}
