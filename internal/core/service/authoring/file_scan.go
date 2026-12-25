package authoring

import (
	"bytes"
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// requireCleanFiles refuses a step that relies on a current file of the Sections that is not clean, a blocked one ahead
// of a waiting one (§7.3.7 step 16). A file sits only on a native-file Deliverable or on a Section that declares no tier.
func (a *Authoring) requireCleanFiles(ctx context.Context, tenantID uuid.UUID, d authoring.Deliverable, sections ...authoring.Section) error {
	var ids []uuid.UUID
	for _, s := range sections {
		if s.CurrentContentVersionID != nil && s.State != authoring.SectionAbandoned && (d.NativeFile || len(s.Tiers) == 0) {
			ids = append(ids, *s.CurrentContentVersionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	versions, err := a.d.Reads.ContentVersionsByID(ctx, tenantID, ids)
	if err != nil {
		return err
	}
	var waiting error
	for _, id := range ids {
		v := versions[id]
		refusal := v.FileRefusal()
		if refusal != nil && !v.Pending() {
			return refusal
		}
		if refusal != nil {
			waiting = refusal
		}
	}
	return waiting
}

// What a late verdict writes on a Deliverable (§7.3.7 step 13).
const (
	causeFileBlocked      = "file_blocked"
	eventFileQuarantined  = "TenderDocumentQuarantined"
	traceDocumentScanning = "document_scan"
)

// scannedFile is a file version with its Section and Deliverable.
type scannedFile struct {
	version     authoring.ContentVersion
	section     authoring.Section
	deliverable authoring.Deliverable
}

func (a *Authoring) scannedFiles(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) ([]scannedFile, error) {
	out := make([]scannedFile, len(versionIDs))
	for i, id := range versionIDs {
		f := &out[i]
		var err error
		if f.version, err = a.d.Store.ContentVersionRow(ctx, tenantID, id); err != nil {
			return nil, err
		}
		if f.section, err = a.d.Reads.Section(ctx, tenantID, tenderID, f.version.SectionID); err != nil {
			return nil, err
		}
		if f.deliverable, err = a.d.Reads.Deliverable(ctx, tenantID, tenderID, f.section.DeliverableID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// PrepareFiles reads who the events of a verdict name, and whether an approval has stored its sealed object, before the
// transaction (§7.3.7 steps 13 and 15). A restricted Tender names only a user with a checked grant.
func (a *Authoring) PrepareFiles(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) (authoring.FileNotice, error) {
	notice := authoring.FileNotice{Users: map[uuid.UUID][]uuid.UUID{}, Holders: map[uuid.UUID][]uuid.UUID{}, SealStored: map[uuid.UUID]bool{}}
	var t lifecycle.Tender
	var files []scannedFile
	artifacts := map[uuid.UUID]uuid.UUID{}
	err := a.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		if t, err = a.d.Tenders.Lock(ctx, tenantID, tenderID); err != nil {
			return err
		}
		if files, err = a.scannedFiles(ctx, tenantID, tenderID, versionIDs); err != nil {
			return err
		}
		ids := make([]uuid.UUID, len(files))
		for i, f := range files {
			ids[i] = f.deliverable.ID
		}
		live, err := a.d.Artifacts.Live(ctx, tenantID, ids)
		for deliverable, summary := range live {
			artifacts[deliverable] = summary.ID
		}
		return err
	})
	if err != nil {
		return authoring.FileNotice{}, err
	}
	// The jobs that call this carry no request identity, and a read outside a transaction sees no row without the tenant.
	if scoper, ok := a.d.Tx.(port.TenantScoper); ok {
		ctx = scoper.Scope(ctx, tenantID)
	}
	system := identity.Identity{TenantID: tenantID, System: true, RequestID: traceDocumentScanning}
	for _, f := range files {
		users := []uuid.UUID{f.version.AuthorID}
		if owner := f.deliverable.OwnerUserID; owner != nil && *owner != f.version.AuthorID {
			users = append(users, *owner)
		}
		// The engine unreachable leaves the event with the department alone.
		steps, _ := a.steps(ctx, system, f.deliverable)
		holding := holders(identity.Identity{UserID: f.version.AuthorID}, steps)
		if t.Restricted {
			users = a.confirmed(ctx, system, tenderID, users)
			holding = a.confirmed(ctx, system, tenderID, holding)
		}
		notice.Users[f.version.ID], notice.Holders[f.version.ID] = users, holding
	}
	for deliverable, artifact := range artifacts {
		// A sealed store that cannot be read leaves the artifact to be voided: the file is closed either way.
		notice.SealStored[deliverable], _ = a.d.ArtifactSeals.SealStored(ctx, tenantID, artifact)
	}
	return notice, nil
}

// LockFiles locks the Deliverables of the files and their Sections, in that order, before the file rows (§10.2).
func (a *Authoring) LockFiles(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) error {
	files, err := a.scannedFiles(ctx, tenantID, tenderID, versionIDs)
	if err != nil {
		return err
	}
	deliverables := make([]uuid.UUID, len(files))
	for i, f := range files {
		deliverables[i] = f.deliverable.ID
	}
	slices.SortFunc(deliverables, func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })
	for _, id := range slices.Compact(deliverables) {
		if _, err := a.d.Store.LockDeliverable(ctx, tenantID, tenderID, id); err != nil {
			return err
		}
		if _, err := a.d.Store.LockSections(ctx, tenantID, id); err != nil {
			return err
		}
	}
	return nil
}

// FilesCleared appends ContentVersionCleared for each version and applies the moves a current one was waiting for
// (§7.3.7 step 15).
func (a *Authoring) FilesCleared(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID, notice authoring.FileNotice) error {
	id := identity.Identity{TenantID: tenantID, System: true, RequestID: traceDocumentScanning}
	t, err := a.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	for _, versionID := range versionIDs {
		v, err := a.d.Store.ContentVersionRow(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		sec, err := a.d.Store.LockSection(ctx, tenantID, tenderID, v.SectionID)
		if err != nil {
			return err
		}
		d, err := a.d.Store.LockDeliverable(ctx, tenantID, tenderID, sec.DeliverableID)
		if err != nil {
			return err
		}
		moves := sec.CurrentContentVersionID != nil && *sec.CurrentContentVersionID == v.ID && sec.State == authoring.SectionDrafting &&
			open(t) == nil && (d.State == authoring.DeliverableNotStarted || d.State == authoring.DeliverableInPreparation)
		if moves {
			state, tier := authoring.AfterContent(sec)
			if sec, err = a.d.Store.MoveSection(ctx, sec, state, tier); err != nil {
				return err
			}
			if d, err = a.afterFirstContent(ctx, id, d, sec); err != nil {
				return err
			}
		}
		seq, err := a.append(ctx, id, tenderID, authoring.EntryContentCleared, authoring.ClearedFacts(v, tenderID, sec))
		if err != nil {
			return err
		}
		if !moves {
			continue
		}
		if err := a.enqueue(ctx, tenantID, tenderID, authoring.EventSectionSubmitted,
			a.submittedEvent(v, d, sec, recipientList(t.Restricted, d, notice.Holders[v.ID]), seq)); err != nil {
			return err
		}
	}
	return nil
}

// FilesBlocked appends ContentVersionBlocked and tells the author of each version. A late one also names the
// Deliverable's owner and voids the rendered artifact, unless an approval of it is under way; the Section and
// Deliverable keep their states (§7.3.7 step 13).
func (a *Authoring) FilesBlocked(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs, late []uuid.UUID, reason string,
	notice authoring.FileNotice,
) error {
	id := identity.Identity{TenantID: tenantID, System: true, RequestID: traceDocumentScanning}
	t, err := a.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	files, err := a.scannedFiles(ctx, tenantID, tenderID, versionIDs)
	if err != nil {
		return err
	}
	voided := map[uuid.UUID]bool{}
	for _, f := range files {
		v, d := f.version, f.deliverable
		isLate := slices.Contains(late, v.ID)
		if isLate && !voided[d.ID] {
			voided[d.ID] = true
			if err := a.voidBlockedArtifact(ctx, id, tenderID, d.ID, notice); err != nil {
				return err
			}
		}
		if _, err := a.append(ctx, id, tenderID, authoring.EntryContentBlocked, authoring.BlockedFacts(v, tenderID, reason)); err != nil {
			return err
		}
		if err := a.enqueue(ctx, tenantID, tenderID, eventFileQuarantined, map[string]any{
			"tender_id": tenderID, "deliverable_id": d.ID, "content_version_id": v.ID, "failure_count": 0, "reason": reason,
			"recipients": blockedRecipients(t.Restricted, v, d, isLate, notice.Users[v.ID]),
		}); err != nil {
			return err
		}
	}
	return nil
}

// blockedRecipients are the author and, when late, the owner; the Tender Admins are addressed by role (§17). A
// restricted Tender names those among confirmed.
func blockedRecipients(restricted bool, v authoring.ContentVersion, d authoring.Deliverable, late bool, confirmed []uuid.UUID) []map[string]any {
	users := []uuid.UUID{v.AuthorID}
	if late && d.OwnerUserID != nil && *d.OwnerUserID != v.AuthorID {
		users = append(users, *d.OwnerUserID)
	}
	out := []map[string]any{}
	for _, u := range users {
		if !restricted || slices.Contains(confirmed, u) {
			out = append(out, map[string]any{"kind": "user", "id": u.String()})
		}
	}
	return out
}

func (a *Authoring) voidBlockedArtifact(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID, notice authoring.FileNotice) error {
	live, err := a.d.Artifacts.Live(ctx, id.TenantID, []uuid.UUID{deliverableID})
	summary, ok := live[deliverableID]
	if err != nil || !ok || notice.SealStored[deliverableID] {
		return err
	}
	pending, err := a.d.ArtifactSeals.ApprovalPending(ctx, id.TenantID, summary.ID)
	if err != nil || pending {
		return err
	}
	_, err = a.d.Artifacts.Void(ctx, id.TenantID, tenderID, deliverableID, causeFileBlocked, person(id), id.RequestID)
	return err
}
