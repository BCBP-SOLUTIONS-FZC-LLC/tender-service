package authoring

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portauth.RequiredDocuments = (*Authoring)(nil)

const gapPage = 500

// PrepareRequiredDocuments reads the Domain Profile and seals one gap description for each role the Regime expects, before
// the transaction that checks the Tender's documents opens (§7.2.20 step 2). A Tender with no Regime needs nothing.
func (a *Authoring) PrepareRequiredDocuments(ctx context.Context, tenantID uuid.UUID, regime *string) (profile.RequiredDocumentsInput, error) {
	if regime == nil {
		return profile.RequiredDocumentsInput{}, nil
	}
	prof, err := a.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return profile.RequiredDocumentsInput{}, err
	}
	gaps := map[string]profile.SealedGap{}
	for _, role := range prof.ExpectedRoles(*regime) {
		g, err := a.sealGap(ctx, tenantID, authoring.GapText{Description: "No document of role " + role + " has been received."})
		if err != nil {
			return profile.RequiredDocumentsInput{}, err
		}
		gaps[role] = profile.SealedGap{ID: g.id, Protected: g.protected}
	}
	return profile.RequiredDocumentsInput{Profile: prof, Gaps: gaps}, nil
}

// CheckRequiredDocuments raises a required-document gap for each role the Tender's Regime expects with no live version,
// and closes as re-extracted an open one whose role now has a live version, inside the caller's transaction. A Tender
// with no Regime is not checked (§7.2.20). It makes no peer call: a role the input holds no sealed description for, because
// the Regime changed after the input was prepared, raises no gap, since the change ran its own check.
func (a *Authoring) CheckRequiredDocuments(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in profile.RequiredDocumentsInput) error {
	t, err := a.d.Tenders.Lock(ctx, id.TenantID, tenderID)
	if err != nil || t.Regime == nil {
		return err
	}
	live, err := a.d.Store.LiveDocumentRoles(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	for _, role := range in.Profile.ExpectedRoles(*t.Regime) {
		g, sealed := in.Gaps[role]
		if slices.Contains(live, role) || !sealed {
			continue
		}
		r := role
		if err := a.raiseGap(ctx, id, tenderID, nil, authoring.NewGap{
			ID: g.ID, Source: authoring.GapRequiredDocument, SubjectKey: &r, Protected: g.Protected,
		}); err != nil {
			return err
		}
	}
	open, err := a.openGaps(ctx, id.TenantID, tenderID, authoring.GapRequiredDocument)
	if err != nil {
		return err
	}
	for _, g := range open {
		if g.SubjectKey != nil && slices.Contains(live, *g.SubjectKey) {
			if err := a.closeReExtracted(ctx, id, g); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Authoring) openGaps(ctx context.Context, tenantID, tenderID uuid.UUID, source authoring.GapSource) ([]authoring.Gap, error) {
	return a.d.Store.Gaps(ctx, tenantID, tenderID, portauth.GapFilter{Source: &source, OpenOnly: true, Limit: gapPage})
}

// presentRoles names the required-document gaps whose role now has a live version.
func (a *Authoring) presentRoles(ctx context.Context, tenantID, tenderID uuid.UUID, gaps []authoring.Gap) ([]uuid.UUID, error) {
	live, err := a.d.Store.LiveDocumentRoles(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, g := range gaps {
		if g.Source == authoring.GapRequiredDocument && g.SubjectKey != nil && slices.Contains(live, *g.SubjectKey) {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

// Source removal causes (§6.2.3.17).
const (
	SourceDeleted = "deleted"
	SourceMoved   = "moved"
)

// RemovalNotice reads the recipients of the citation notices of a removed version before the removing transaction
// opens: the step holders of each citing Deliverable with the caller's identity, and on a restricted Tender one batch
// grant check of the holders (§7.2.5 step 6, §6.2.3.1). An engine or grant failure leaves the Deliverable's notice to the
// department, or to nobody on a restricted Tender.
func (a *Authoring) RemovalNotice(ctx context.Context, id identity.Identity, tenderID uuid.UUID, restricted bool, versionID uuid.UUID) (map[uuid.UUID][]map[string]any, error) {
	notice := map[uuid.UUID][]map[string]any{}
	citing, err := a.d.Store.CitingVersions(ctx, id.TenantID, versionID)
	if err != nil {
		return nil, err
	}
	deliverables := map[uuid.UUID]authoring.Deliverable{}
	holding := map[uuid.UUID][]uuid.UUID{}
	var all []uuid.UUID
	queued := map[uuid.UUID]bool{}
	for _, c := range citing {
		if _, done := deliverables[c.DeliverableID]; done {
			continue
		}
		d, err := a.d.Store.DeliverableByID(ctx, id.TenantID, c.DeliverableID)
		if err != nil {
			return nil, err
		}
		if d.TenderID != tenderID {
			continue
		}
		var steps []portlc.Step
		if a.d.Engine != nil {
			steps, _ = a.steps(ctx, id, d)
		}
		deliverables[d.ID], holding[d.ID] = d, holders(id, steps)
		for _, u := range holding[d.ID] {
			if !queued[u] {
				queued[u] = true
				all = append(all, u)
			}
		}
	}
	var confirmed []uuid.UUID
	if restricted {
		confirmed = a.confirmed(ctx, id, tenderID, all)
	}
	for did, d := range deliverables {
		users := holding[did]
		if restricted {
			users = slices.DeleteFunc(slices.Clone(users), func(u uuid.UUID) bool { return !slices.Contains(confirmed, u) })
		}
		notice[did] = recipientList(restricted, d, users)
	}
	return notice, nil
}

// SourceRemoved enqueues one TenderSectionSourceRemoved for each Section whose content version cites the deleted or
// moved document version, with the recipients the notice read, inside the caller's transaction (§7.2.5 step 6, §7.2.7
// step 9). A Deliverable the notice did not read, or a notice read before the Tender was restricted, names no step
// holder.
func (a *Authoring) SourceRemoved(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID, cause string, notice map[uuid.UUID][]map[string]any) error {
	citing, err := a.d.Store.CitingVersions(ctx, id.TenantID, versionID)
	if err != nil || len(citing) == 0 {
		return err
	}
	t, err := a.d.Tenders.Lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	seq, err := a.d.Store.ChainSeq(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	seen := map[uuid.UUID]bool{}
	for _, c := range citing {
		if seen[c.SectionID] {
			continue
		}
		seen[c.SectionID] = true
		d, err := a.d.Store.DeliverableByID(ctx, id.TenantID, c.DeliverableID)
		if err != nil {
			return err
		}
		if d.TenderID != tenderID {
			continue
		}
		recipients, read := notice[d.ID]
		if !read || (t.Restricted && namesDepartment(recipients)) {
			recipients = recipientList(t.Restricted, d, nil)
		}
		if err := a.enqueue(ctx, id.TenantID, tenderID, authoring.EventSectionSourceRemoved, map[string]any{
			"tender_id": tenderID, "deliverable_id": d.ID, "section_id": c.SectionID, "content_version_id": c.ContentVersionID,
			"document_version_id": versionID, "cause": cause, "recipients": recipients,
			"occurred_at": a.at(), "chain_seq": seq,
		}); err != nil {
			return err
		}
	}
	return nil
}

// namesDepartment reports whether the recipients include a department, which only a notice of an unrestricted Tender does.
func namesDepartment(recipients []map[string]any) bool {
	return slices.ContainsFunc(recipients, func(r map[string]any) bool { return r["kind"] == "department" })
}

// SealKeyGaps encrypts the gap text of each field with no supporting evidence, before the completion's transaction.
func (a *Authoring) SealKeyGaps(ctx context.Context, tenantID uuid.UUID, missing []string) ([]portdoc.SealedKeyGap, error) {
	out := make([]portdoc.SealedKeyGap, 0, len(missing))
	for _, key := range missing {
		g, err := a.sealGap(ctx, tenantID, authoring.GapText{Description: "The extraction found no supporting evidence for " + key + "."})
		if err != nil {
			return nil, err
		}
		out = append(out, portdoc.SealedKeyGap{Key: key, ID: g.id, Protected: g.protected})
	}
	return out, nil
}

// KeyFieldsExtracted raises a key-information gap for each field the extraction found no supporting evidence for, and
// closes as re-extracted an open one whose field now has an outcome, in the completion's transaction (§7.2.14 step 10,
// §7.3.20 step 11).
func (a *Authoring) KeyFieldsExtracted(ctx context.Context, tenantID, tenderID uuid.UUID, missing []portdoc.SealedKeyGap, present []string) error {
	id := systemIdentity(tenantID, generationConsumer)
	for _, g := range missing {
		k := g.Key
		if err := a.raiseGap(ctx, id, tenderID, nil, authoring.NewGap{
			ID: g.ID, Source: authoring.GapKeyInformationField, SubjectKey: &k, Protected: g.Protected,
		}); err != nil {
			return err
		}
	}
	open, err := a.openGaps(ctx, tenantID, tenderID, authoring.GapKeyInformationField)
	if err != nil {
		return err
	}
	for _, g := range open {
		if g.SubjectKey != nil && slices.Contains(present, *g.SubjectKey) {
			if err := a.closeReExtracted(ctx, id, g); err != nil {
				return err
			}
		}
	}
	return nil
}

var _ portauth.OwnedNodes = (*Authoring)(nil)

// NodeOwned reports whether the node is a tier node of a Deliverable of the Stage or the participation node of one of
// its questions, read to the last page (§7.1.24 step 3).
func (a *Authoring) NodeOwned(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, nodeKey string) (bool, error) {
	deliverables, err := a.d.Reads.DeliverablesOfStage(ctx, tenantID, stageID)
	if err != nil {
		return false, err
	}
	for _, d := range deliverables {
		if d.Nodes.TierOf(nodeKey) > 0 {
			return true, nil
		}
	}
	var after uuid.UUID
	for {
		page, err := a.d.Store.Questions(ctx, tenantID, tenderID, portauth.QuestionFilter{StageID: &stageID, After: after, Limit: gapPage})
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(page, func(q authoring.Question) bool { return q.NodeKey == nodeKey }) {
			return true, nil
		}
		if len(page) < gapPage {
			return false, nil
		}
		after = page[len(page)-1].ID
	}
}

var _ portauth.RoledDeliverables = (*Authoring)(nil)

func (a *Authoring) DeliverableRole(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (portauth.DeliverableRole, error) {
	d, err := a.d.Store.DeliverableByID(ctx, tenantID, deliverableID)
	if err != nil {
		return portauth.DeliverableRole{}, err
	}
	if d.TenderID != tenderID {
		return portauth.DeliverableRole{}, authoring.ErrNotFound
	}
	st, err := a.d.Tenders.Stage(ctx, tenantID, tenderID, d.StageID)
	if err != nil {
		return portauth.DeliverableRole{}, err
	}
	out := portauth.DeliverableRole{ID: d.ID, Key: d.Key, StageID: d.StageID, StageType: st.Type, State: d.State}
	prof, err := a.d.Profiles.Pinned(ctx, tenantID, d.ProfileVersion)
	if err != nil {
		return out, err
	}
	if t, ok := prof.StageType(st.Type); ok {
		for role, key := range t.DeliverableRoles {
			if key == d.Key {
				out.Role = role
			}
		}
	}
	return out, nil
}

// SectionsDependOn reports whether a Section of the Tender holds a current version written against the Key Tender
// Information version, so a change of its fields may make a new version an addendum (§7.2.13 step 1).
func (a *Authoring) SectionsDependOn(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error) {
	return a.d.Store.SectionsWrittenAgainst(ctx, tenantID, tenderID, ktiVersionID)
}
