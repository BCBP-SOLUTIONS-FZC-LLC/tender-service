package authoring

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultContentVersion = "content_version"

type Submission struct {
	SectionRecordVersion     int64
	DraftRecordVersion       int64
	GenerationID             *string
	GenerationSectionVersion *string
	KTIVersionID             *uuid.UUID
	CausedByCommentID        *uuid.UUID
}

// Submitted is a recorded content version with the states it left.
type Submitted struct {
	Version          authoring.ContentVersion
	SectionState     authoring.SectionState
	TierReached      authoring.Tier
	DeliverableState authoring.DeliverableState
}

// factGap is a required-fact gap description, encrypted before the transaction.
type factGap struct {
	key string
	gap sealedGap
}

// SubmitDraft records the draft as the Section's new current version (§7.3.6 with source draft).
func (a *Authoring) SubmitDraft(ctx context.Context, id identity.Identity, key *write.Key, tenderID, sectionID uuid.UUID, in Submission) (Submitted, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Submitted{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return Submitted{}, false, err
		}
		return a.submitted(ctx, id, tenderID, sectionID, res.ID)
	}
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return Submitted{}, false, err
	}
	if err := open(tg.tender); err != nil {
		return Submitted{}, false, err
	}
	if id.LevelIn(tg.deliverable.OwningDepartmentID) < identity.LevelPreparator {
		return Submitted{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	steps, err := a.steps(ctx, id, tg.deliverable)
	if err != nil {
		return Submitted{}, false, err
	}
	if !holds(steps, tg.deliverable, id.UserID) {
		return Submitted{}, false, errcode.New(errcode.NotStepHolder, "")
	}
	if err := writable(tg); err != nil {
		return Submitted{}, false, err
	}
	prep, prepErr := a.prepareDraft(ctx, id, tg, steps, in)
	if prepErr != nil && !deferred(prepErr) {
		return Submitted{}, false, prepErr
	}
	var out Submitted
	res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		if prepErr != nil {
			return idempotency.Result{}, prepErr
		}
		var err error
		out, err = a.record(ctx, id, tenderID, tg.deliverable.ID, in.SectionRecordVersion, prep, &prep.draftVersion)
		return idempotency.Result{Status: 201, Type: resultContentVersion, ID: prep.version.ID}, err
	})
	if err != nil || !replayed {
		return out, replayed, err
	}
	return a.submitted(ctx, id, tenderID, sectionID, res.ID)
}

// prepared is a draft submission read, checked, encrypted and stored before its transaction.
type prepared struct {
	version      authoring.ContentVersion
	draftVersion int64
	text         string
	recipients   []map[string]any
	missing      []factGap
	// statement is the unsupported-statement gap of a generated version (§7.3.20 step 15).
	statement *sealedGap
}

// deferred is a refusal that a replay of the same key must not answer, because the first request deleted the draft.
func deferred(err error) bool {
	e, ok := errcode.As(err)
	return ok && (e.Code == errcode.DraftNotFound || e.Code == errcode.OptimisticLockConflict)
}

func (a *Authoring) prepareDraft(ctx context.Context, id identity.Identity, tg target, steps []portlc.Step, in Submission) (prepared, error) {
	sectionID := tg.section.ID
	draft, err := a.d.Store.Draft(ctx, id.TenantID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return prepared{}, errcode.New(errcode.DraftNotFound, "")
	}
	if err != nil {
		return prepared{}, err
	}
	if draft.RecordVersion != in.DraftRecordVersion {
		return prepared{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", draft.RecordVersion)
	}
	text, err := a.decrypt(ctx, id.TenantID, tableDraft, sectionID, draft.Protected)
	if err != nil {
		return prepared{}, err
	}
	kti, err := a.ktiVersion(ctx, id.TenantID, tg.tender.ID, in.KTIVersionID)
	if err != nil {
		return prepared{}, err
	}
	cited, err := a.carriedCitations(ctx, id.TenantID, tg.section)
	if err != nil {
		return prepared{}, err
	}
	p, err := a.sealContent(ctx, id, tg, steps, text, authoring.ContentVersion{
		KTIVersionID: kti, CausedByCommentID: in.CausedByCommentID, CitedDocumentVersions: cited,
	})
	p.draftVersion = draft.RecordVersion
	return p, err
}

// sealContent checks the required facts of the text, encrypts it and stores it as the new version's object, before
// the transaction (§7.3.6 step 9, §7.3.20 step 14).
func (a *Authoring) sealContent(ctx context.Context, id identity.Identity, tg target, steps []portlc.Step, text string, v authoring.ContentVersion) (prepared, error) {
	missing, err := a.requiredFacts(ctx, id, tg, text)
	if err != nil {
		return prepared{}, err
	}
	v.ID, v.TenantID, v.SectionID, v.AuthorID = a.newID(), id.TenantID, tg.section.ID, id.UserID
	v.ObjectKey = authoring.ContentObjectKey(id.TenantID, tg.section.ID, v.ID)
	ciphertext, err := a.d.Crypto.Encrypt(ctx, id.TenantID, tableContent, v.ID, []byte(text))
	if err != nil {
		return prepared{}, err
	}
	if v.ContentHash, err = a.putObject(ctx, v.ObjectKey, []byte(ciphertext)); err != nil {
		return prepared{}, err
	}
	return prepared{version: v, text: text, recipients: a.recipients(ctx, id, tg.tender, tg.deliverable, steps), missing: missing}, nil
}

// SubmitGeneration records generated text as the Section's new current version (§7.3.6 with source generation).
func (a *Authoring) SubmitGeneration(ctx context.Context, id identity.Identity, key *write.Key, tenderID, sectionID uuid.UUID, in Submission) (Submitted, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Submitted{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return Submitted{}, false, err
		}
		return a.submitted(ctx, id, tenderID, sectionID, res.ID)
	}
	tg, err := a.target(ctx, id, tenderID, sectionID, access.LevelEdit)
	if err != nil {
		return Submitted{}, false, err
	}
	if err := open(tg.tender); err != nil {
		return Submitted{}, false, err
	}
	if id.LevelIn(tg.deliverable.OwningDepartmentID) < identity.LevelPreparator {
		return Submitted{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	steps, err := a.steps(ctx, id, tg.deliverable)
	if err != nil {
		return Submitted{}, false, err
	}
	if !holds(steps, tg.deliverable, id.UserID) {
		return Submitted{}, false, errcode.New(errcode.NotStepHolder, "")
	}
	if err := writable(tg); err != nil {
		return Submitted{}, false, err
	}
	prep, err := a.prepareGeneration(ctx, id, tg, steps, in)
	if err != nil {
		return Submitted{}, false, err
	}
	var out Submitted
	res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		out, err = a.record(ctx, id, tenderID, tg.deliverable.ID, in.SectionRecordVersion, prep, nil)
		return idempotency.Result{Status: 201, Type: resultContentVersion, ID: prep.version.ID}, err
	})
	if err != nil || !replayed {
		return out, false, err
	}
	return a.submitted(ctx, id, tenderID, sectionID, res.ID)
}

// prepareGeneration reads a generated version's text and groundedness before any write. An Automation run's version
// is named by its generation Section version and cites what its grounding report names; an Assistance draft's is
// named by the citation row its verdict left, which also gives its cited document versions (§7.3.6 steps 6 and 7).
func (a *Authoring) prepareGeneration(ctx context.Context, id identity.Identity, tg target, steps []portlc.Step, in Submission) (prepared, error) {
	notFound := errcode.New(errcode.GenerationVersionNotFound, "")
	if tg.section.EntryKey == nil {
		return prepared{}, notFound
	}
	recorded, err := a.d.Store.GenerationRecorded(ctx, id.TenantID, tg.section.ID, *in.GenerationID, in.GenerationSectionVersion)
	if err != nil {
		return prepared{}, err
	}
	if recorded {
		return prepared{}, errcode.New(errcode.GenerationVersionAlreadyRecorded, "")
	}
	var artefact, version string
	var cited []uuid.UUID
	if in.GenerationSectionVersion != nil {
		run, err := a.d.Store.RunByGeneration(ctx, id.TenantID, *in.GenerationID)
		if errors.Is(err, authoring.ErrNotFound) || (err == nil && (run.DeliverableID != tg.deliverable.ID || run.ArtefactID == nil)) {
			return prepared{}, notFound
		}
		if err != nil {
			return prepared{}, err
		}
		artefact, version = *run.ArtefactID, *in.GenerationSectionVersion
	} else {
		c, err := a.d.Store.Citation(ctx, id.TenantID, *in.GenerationID)
		if errors.Is(err, authoring.ErrNotFound) || (err == nil && c.SectionID != tg.section.ID) {
			return prepared{}, notFound
		}
		if err != nil {
			return prepared{}, err
		}
		artefact, version, cited = c.ArtefactID, strconv.Itoa(c.VersionNo), c.Cited
	}
	sv, err := a.d.Generation.SectionVersion(ctx, id.TenantID, artefact, *tg.section.EntryKey, version)
	if err != nil {
		return prepared{}, err
	}
	if in.GenerationSectionVersion != nil {
		cited = sv.Cited
	}
	kti, err := a.ktiVersion(ctx, id.TenantID, tg.tender.ID, in.KTIVersionID)
	if err != nil {
		return prepared{}, err
	}
	p, err := a.sealContent(ctx, id, tg, steps, sv.Text, authoring.ContentVersion{
		GenerationID: in.GenerationID, GenerationSectionVersion: in.GenerationSectionVersion, KTIVersionID: kti,
		CausedByCommentID: in.CausedByCommentID, CitedDocumentVersions: cited,
	})
	if err != nil || sv.Unsupported == 0 {
		return p, err
	}
	g, err := a.sealGap(ctx, id.TenantID, authoring.GapText{
		Description: "The generated version holds " + strconv.Itoa(sv.Unsupported) + " statements the evidence does not support.",
	})
	p.statement = &g
	return p, err
}

// record writes a content version in one transaction: locks, the version, the Section and Deliverable moves, the
// draft deletion, the required-fact gaps, ContentSubmitted and TenderSectionSubmitted (§7.3.6 steps 10 to 14).
func (a *Authoring) record(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, sectionVersion int64,
	p prepared, draftVersion *int64,
) (Submitted, error) {
	v := p.version
	if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
		return Submitted{}, err
	}
	d, err := a.d.Store.LockDeliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return Submitted{}, err
	}
	sec, err := a.d.Store.LockSection(ctx, id.TenantID, tenderID, v.SectionID)
	if err != nil {
		return Submitted{}, err
	}
	if sec.RecordVersion != sectionVersion {
		return Submitted{}, errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", sec.RecordVersion)
	}
	if d.State != authoring.DeliverableNotStarted && d.State != authoring.DeliverableInPreparation {
		return Submitted{}, errcode.New(errcode.DeliverableStateConflict, "")
	}
	if v.VersionNo, err = a.d.Store.NextVersionNo(ctx, id.TenantID, sec.ID); err != nil {
		return Submitted{}, err
	}
	if v.IsFile() {
		if v, err = a.inheritUpload(ctx, v); err != nil {
			return Submitted{}, err
		}
	}
	if v, err = a.d.Store.InsertContentVersion(ctx, v); err != nil {
		return Submitted{}, err
	}
	if sec.State == authoring.SectionNotStarted && !v.IsFile() {
		if sec, err = a.d.Store.MoveSection(ctx, sec, authoring.SectionDrafting, 0); err != nil {
			return Submitted{}, err
		}
	}
	// A Section is In review or Approved on a file only once it is clean (§7.3.7 step 15).
	state, tier := authoring.AfterContent(sec)
	if v.Pending() {
		state, tier = authoring.SectionDrafting, 0
	}
	if sec, err = a.d.Store.RecordContent(ctx, sec, v.ID, state, tier); err != nil {
		return Submitted{}, err
	}
	if draftVersion != nil {
		if err := a.deleteSubmittedDraft(ctx, id.TenantID, sec.ID, *draftVersion); err != nil {
			return Submitted{}, err
		}
	}
	if !v.Pending() || d.Nodes.Prepare != nil {
		if d, err = a.afterFirstContent(ctx, id, d, sec); err != nil {
			return Submitted{}, err
		}
	}
	// A file holds no text to read facts from.
	if !v.IsFile() {
		if err := a.factGaps(ctx, id, d, sec, p.text, p.missing); err != nil {
			return Submitted{}, err
		}
	}
	if p.statement != nil {
		if err := a.raiseGap(ctx, id, tenderID, &d.ID, authoring.NewGap{
			ID: p.statement.id, Source: authoring.GapUnsupportedStatement, SectionID: &sec.ID, Protected: p.statement.protected,
		}); err != nil {
			return Submitted{}, err
		}
	}
	seq, err := a.append(ctx, id, tenderID, authoring.EntryContentSubmitted, authoring.SubmittedFacts(v, sec, draftVersion))
	if err != nil {
		return Submitted{}, err
	}
	// A pending file is announced by the verdict that makes it clean.
	if !v.Pending() {
		err = a.enqueue(ctx, id.TenantID, tenderID, authoring.EventSectionSubmitted,
			a.submittedEvent(v, d, sec, p.recipients, seq))
	}
	return Submitted{Version: v, SectionState: sec.State, TierReached: sec.TierReached, DeliverableState: d.State}, err
}

func (a *Authoring) submittedEvent(v authoring.ContentVersion, d authoring.Deliverable, sec authoring.Section,
	recipients []map[string]any, seq int64,
) map[string]any {
	return map[string]any{
		"tender_id": d.TenderID, "deliverable_id": d.ID, "section_id": sec.ID, "content_version_id": v.ID, "version_no": v.VersionNo,
		"author_id": v.AuthorID, "tier_reached": int(sec.TierReached), "section_state": string(sec.State),
		"from_generation": v.GenerationID != nil, "is_file": v.IsFile(), "kti_version_id": optID(v.KTIVersionID),
		"recipients": recipients, "occurred_at": a.at(), "chain_seq": seq,
	}
}

// deleteSubmittedDraft deletes the draft the submission read. A draft saved again or discarded since the read is not
// deleted unseen: the submission answers the conflict and the transaction rolls back (§7.3.6 step 10).
func (a *Authoring) deleteSubmittedDraft(ctx context.Context, tenantID, sectionID uuid.UUID, draftVersion int64) error {
	deleted, err := a.d.Store.DeleteDraft(ctx, tenantID, sectionID, &draftVersion)
	if err != nil || deleted {
		return err
	}
	current, err := a.d.Store.Draft(ctx, tenantID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return errcode.New(errcode.DraftNotFound, "")
	}
	if err != nil {
		return err
	}
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current.RecordVersion)
}

// afterFirstContent moves a Not started Deliverable to In preparation on its first content version. A Deliverable
// whose Sections declare no tier stays Not started until every mandatory Section holds its filed version, and then
// moves to Approved (§7.3.6 step 13, §7.3.7 step 8).
func (a *Authoring) afterFirstContent(ctx context.Context, id identity.Identity, d authoring.Deliverable, sec authoring.Section) (authoring.Deliverable, error) {
	if d.State != authoring.DeliverableNotStarted {
		return d, nil
	}
	if d.Nodes.Prepare != nil {
		return a.moveDeliverable(ctx, id, d, authoring.DeliverableInPreparation, authoring.CauseFirstContent, []uuid.UUID{sec.ID})
	}
	sections, err := a.d.Store.LockSections(ctx, id.TenantID, d.ID)
	if err != nil {
		return d, err
	}
	for _, s := range sections {
		if s.Mandatory && s.State != authoring.SectionApproved && s.State != authoring.SectionAbandoned {
			return d, nil
		}
	}
	return a.moveDeliverable(ctx, id, d, authoring.DeliverableApproved, authoring.CauseApprovedWithoutTier, []uuid.UUID{sec.ID})
}

// factGaps raises a required-fact gap for each fact the version does not name and closes, as re-extracted, an open
// required-fact gap of the Section whose fact the version names (§7.3.20 step 14).
func (a *Authoring) factGaps(ctx context.Context, id identity.Identity, d authoring.Deliverable, sec authoring.Section, text string, missing []factGap) error {
	for _, m := range missing {
		k := m.key
		if err := a.raiseGap(ctx, id, d.TenderID, &d.ID, authoring.NewGap{
			ID: m.gap.id, Source: authoring.GapRequiredFact, SubjectKey: &k, SectionID: &sec.ID, Protected: m.gap.protected,
		}); err != nil {
			return err
		}
	}
	open, err := a.d.Store.OpenGapsOfSection(ctx, id.TenantID, sec.ID, authoring.GapRequiredFact)
	if err != nil {
		return err
	}
	for _, g := range open {
		if g.SubjectKey == nil {
			continue
		}
		if _, named := authoring.NamedFacts(text, []string{*g.SubjectKey}); len(named) == 1 {
			if err := a.closeReExtracted(ctx, id, g); err != nil {
				return err
			}
		}
	}
	return nil
}

// requiredFacts reads the required facts of the Section's type from the Deliverable's pinned profile and encrypts a
// description for each one the text does not name, before the transaction (§7.3.20 step 14).
func (a *Authoring) requiredFacts(ctx context.Context, id identity.Identity, tg target, text string) ([]factGap, error) {
	if tg.section.Type == nil {
		return nil, nil
	}
	prof, err := a.d.Profiles.Pinned(ctx, id.TenantID, tg.deliverable.ProfileVersion)
	if err != nil {
		return nil, err
	}
	missing, _ := authoring.NamedFacts(text, prof.RequiredFacts(string(*tg.section.Type)))
	out := make([]factGap, 0, len(missing))
	for _, k := range missing {
		g, err := a.sealGap(ctx, id.TenantID, authoring.GapText{Description: "The Section does not state the fact " + k + "."})
		if err != nil {
			return nil, err
		}
		out = append(out, factGap{key: k, gap: g})
	}
	return out, nil
}

// ktiVersion is the requested Key Tender Information version when it belongs to the Tender, else the latest (§7.3.6 step 8).
func (a *Authoring) ktiVersion(ctx context.Context, tenantID, tenderID uuid.UUID, requested *uuid.UUID) (*uuid.UUID, error) {
	latest, err := a.d.Reads.LatestKTI(ctx, tenantID, tenderID)
	if err != nil || requested == nil || latest == nil {
		return latest, err
	}
	ok, err := a.d.Store.KTIVersionOfTender(ctx, tenantID, tenderID, *requested)
	if err != nil || !ok {
		return latest, err
	}
	return requested, nil
}

// carriedCitations are the cited document versions of the Section's current version, carried through a person's
// edit (§7.3.6 step 7).
func (a *Authoring) carriedCitations(ctx context.Context, tenantID uuid.UUID, s authoring.Section) ([]uuid.UUID, error) {
	if s.CurrentContentVersionID == nil {
		return nil, nil
	}
	cur, err := a.d.Reads.ContentVersionsByID(ctx, tenantID, []uuid.UUID{*s.CurrentContentVersionID})
	return cur[*s.CurrentContentVersionID].CitedDocumentVersions, err
}

func (a *Authoring) submitted(ctx context.Context, id identity.Identity, tenderID, sectionID, versionID uuid.UUID) (Submitted, bool, error) {
	v, err := a.d.Reads.ContentVersion(ctx, id.TenantID, sectionID, versionID)
	if err != nil {
		return Submitted{}, true, err
	}
	s, err := a.d.Reads.Section(ctx, id.TenantID, tenderID, sectionID)
	if err != nil {
		return Submitted{}, true, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, s.DeliverableID)
	return Submitted{Version: v, SectionState: s.State, TierReached: s.TierReached, DeliverableState: d.State}, true, err
}

func holds(steps []portlc.Step, d authoring.Deliverable, user uuid.UUID) bool {
	return slices.ContainsFunc(steps, func(s portlc.Step) bool {
		return d.Nodes.TierOf(s.NodeKey) == authoring.TierPrepare && slices.Contains(s.Holders, user)
	})
}
