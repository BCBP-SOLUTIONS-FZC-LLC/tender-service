package documents

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	// maxLinkUploads bounds the files a handover takes by hand (LLD §7.2.23 step 6).
	maxLinkUploads = 100
	// refiledRuns bounds the runs of a recording whose handover is filed under it. A held handover is filed once, so the
	// second run sees the Tender.
	refiledRuns = 3
)

var errRefiled = errors.New("the handover was filed after it was read")

// LinkView is one file link with its address, which is nil once the purge cleared the mail's text.
type LinkView struct {
	lifecycle.FileLink
	URL  *string
	Text *string
}

type LinkRecording struct {
	Versions []documents.Version
	Link     LinkView
}

// LinkUploadURLs mints one staging slot per file a person downloaded from a link (LLD §7.2.23 step 4).
func (h *Handovers) LinkUploadURLs(ctx context.Context, id identity.Identity, handoverID uuid.UUID, linkNo int,
	files []documents.Recording,
) ([]documents.Slot, error) {
	stored, link, err := h.linkTarget(ctx, id, handoverID, linkNo)
	if err != nil {
		return nil, err
	}
	if err := takesUploads(link); err != nil {
		return nil, err
	}
	uploads := make([]documents.Upload, len(files))
	for i, f := range files {
		if err := h.docs.checkSize(f.Upload.SizeBytes, f.Archive); err != nil {
			return nil, err
		}
		uploads[i] = f.Upload
	}
	// Each file's own bound is checked above, so the mint takes the wider one.
	return h.docs.mintSlots(ctx, id, uploads, h.docs.cfg.ArchiveMaxBytes > h.docs.cfg.DocumentMaxBytes, func(hash string) (documents.Version, error) {
		if stored.TenderID == nil {
			return documents.Version{}, documents.ErrNotFound
		}
		return h.docs.store.LiveOriginal(ctx, id.TenantID, *stored.TenderID, hash)
	})
}

// linkTarget authorizes a link route and reads the handover and its link (LLD §7.2.23 steps 1 and 2).
func (h *Handovers) linkTarget(ctx context.Context, id identity.Identity, handoverID uuid.UUID, linkNo int,
) (lifecycle.Handover, lifecycle.FileLink, error) {
	var none lifecycle.FileLink
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return lifecycle.Handover{}, none, err
	}
	stored, err := h.read(ctx, id.TenantID, handoverID)
	if err != nil {
		return stored, none, err
	}
	if stored.State != lifecycle.HandoverHeld && !stored.State.Filed() {
		return stored, none, errcode.New(errcode.HandoverRejected, "")
	}
	if stored.TenderID != nil {
		t, err := h.docs.tenders.Load(ctx, id, *stored.TenderID, access.LevelEdit, true)
		if e, ok := errcode.As(err); ok && e.Code == errcode.TenderNotFound {
			return stored, none, errcode.New(errcode.HandoverNotFound, "")
		}
		if err != nil {
			return stored, none, err
		}
		if t.State.Closed() {
			return stored, none, errcode.New(errcode.TenderClosed, "")
		}
	}
	link, err := h.link(ctx, id.TenantID, handoverID, linkNo)
	return stored, link, err
}

func (h *Handovers) link(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int) (lifecycle.FileLink, error) {
	links, err := h.store.Links(ctx, tenantID, []uuid.UUID{handoverID})
	if err != nil {
		return lifecycle.FileLink{}, err
	}
	for _, l := range links[handoverID] {
		if l.LinkNo == linkNo {
			return l, nil
		}
	}
	return lifecycle.FileLink{}, errcode.New(errcode.HandoverLinkNotFound, "")
}

func takesUploads(l lifecycle.FileLink) error {
	if l.State != lifecycle.LinkNeedsDownload && l.State != lifecycle.LinkUploaded {
		return errcode.New(errcode.HandoverLinkStateInvalid, "")
	}
	return nil
}

// lockLink locks the handover, the Tender of a filed one, then the link row, and checks their states again (LLD §7.2.23
// step 6). A caller that drafted from an earlier read passes a check of the locked handover, run before the Tender lock.
func (h *Handovers) lockLink(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int,
	still func(lifecycle.Handover) error,
) (lifecycle.Handover, *lifecycle.Tender, lifecycle.FileLink, error) {
	var link lifecycle.FileLink
	locked, err := h.store.LockHandover(ctx, tenantID, handoverID)
	if err != nil {
		return locked, nil, link, err
	}
	if locked.State != lifecycle.HandoverHeld && !locked.State.Filed() {
		return locked, nil, link, errcode.New(errcode.HandoverRejected, "")
	}
	if still != nil {
		if err := still(locked); err != nil {
			return locked, nil, link, err
		}
	}
	var tender *lifecycle.Tender
	if locked.TenderID != nil {
		t, err := h.docs.tenders.Lock(ctx, tenantID, *locked.TenderID)
		if err != nil {
			return locked, nil, link, err
		}
		if t.State.Closed() {
			return locked, nil, link, errcode.New(errcode.TenderClosed, "")
		}
		tender = &t
	}
	link, err = h.store.LinkForUpdate(ctx, tenantID, handoverID, linkNo)
	return locked, tender, link, err
}

// chainOf is the chain of the Tender the handover names, or the tenant's.
func chainOf(h lifecycle.Handover) uuid.UUID {
	switch {
	case h.TenderID != nil:
		return *h.TenderID
	case h.MatchedTenderID != nil:
		return *h.MatchedTenderID
	}
	return h.TenantID
}

func (h *Handovers) linkMarked(ctx context.Context, id identity.Identity, stored lifecycle.Handover, linkNo int,
	state lifecycle.LinkState, versions []uuid.UUID,
) error {
	ids := make([]any, len(versions))
	for i, v := range versions {
		ids[i] = v.String()
	}
	_, err := h.append(ctx, id.TenantID, chainOf(stored), lifecycle.EntryHandoverLinkMarked, person(id), id.RequestID, map[string]any{
		"handover_id": stored.ID, "tender_id": optUUID(stored.TenderID), "link_no": linkNo, "state": string(state),
		"actor_kind": string(evidence.ActorPerson), "document_version_ids": ids,
	})
	return err
}

// linkView adds the link's address from the handover's content.
func (h *Handovers) linkView(ctx context.Context, stored lifecycle.Handover, l lifecycle.FileLink) (LinkView, error) {
	view := LinkView{FileLink: l}
	contents, err := h.contents(ctx, stored.TenantID, []lifecycle.Handover{stored})
	if err != nil || contents[0] == nil || l.LinkNo > len(contents[0].Links) {
		return view, err
	}
	mail := contents[0].Links[l.LinkNo-1]
	view.URL, view.Text = &mail.URL, &mail.Text
	return view, nil
}

// RecordLinkFiles records the uploaded files as versions of the handover and marks the link uploaded (LLD §7.2.23
// steps 5 and 6).
func (h *Handovers) RecordLinkFiles(ctx context.Context, id identity.Identity, key *write.Key, handoverID uuid.UUID, linkNo int,
	items []documents.Recording,
) (LinkRecording, bool, error) {
	if _, done, err := h.docs.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return LinkRecording{}, false, err
		}
		out, err := h.linkRecorded(ctx, id, handoverID, linkNo, items)
		return out, true, err
	}
	for run := 1; ; run++ {
		out, replayed, err := h.recordLinkFiles(ctx, id, key, handoverID, linkNo, items)
		if !errors.Is(err, errRefiled) || run == refiledRuns {
			return out, replayed, err
		}
	}
}

// recordLinkFiles is one run of the recording from its first step.
func (h *Handovers) recordLinkFiles(ctx context.Context, id identity.Identity, key *write.Key, handoverID uuid.UUID, linkNo int,
	items []documents.Recording,
) (LinkRecording, bool, error) {
	stored, link, err := h.linkTarget(ctx, id, handoverID, linkNo)
	if err != nil {
		return LinkRecording{}, false, err
	}
	if err := takesUploads(link); err != nil {
		return LinkRecording{}, false, err
	}
	if len(items) > documents.MaxBatch {
		return LinkRecording{}, false, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	drafts, err := h.linkDrafts(ctx, id, stored, linkNo, items)
	if err != nil {
		return LinkRecording{}, false, err
	}
	var required profile.RequiredDocumentsInput
	var holders []uuid.UUID
	if stored.TenderID != nil {
		t, err := h.docs.tenders.Load(ctx, id, *stored.TenderID, access.LevelEdit, true)
		if err != nil {
			return LinkRecording{}, false, err
		}
		holders = h.docs.tenders.Holders(ctx, t, id.UserID)
		if required, err = prepareRequired(ctx, h.docs.hooks, id.TenantID, t.Regime); err != nil {
			return LinkRecording{}, false, err
		}
	}
	var filed []documents.Version
	var dupObjects []string
	replayed, err := h.docs.local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		filed, dupObjects = nil, nil
		result := idempotency.Result{Status: 201, Type: resultHandover, ID: handoverID}
		locked, tender, link, err := h.lockLink(ctx, id.TenantID, handoverID, linkNo, func(l lifecycle.Handover) error {
			if !sameTender(l.TenderID, stored.TenderID) {
				return errRefiled
			}
			return nil
		})
		if err != nil {
			return result, err
		}
		if err := takesUploads(link); err != nil {
			return result, err
		}
		var inserted []uuid.UUID
		for _, v := range drafts {
			recorded, err := h.alreadyRecorded(ctx, v)
			if err != nil {
				return result, err
			}
			if recorded {
				continue
			}
			var dup bool
			if tender != nil {
				var out documents.Version
				if out, dup, err = h.docs.insert(ctx, person(id), id.RequestID, *tender, v, nil, holders); err == nil {
					filed = append(filed, out)
				}
			} else {
				v.ReceivedAt = h.docs.now()
				var ok bool
				if _, ok, err = h.docs.store.Insert(ctx, v); err == nil && !ok {
					err = errcode.New(errcode.UploadNotFound, "")
				}
			}
			if err != nil {
				return result, err
			}
			if dup {
				dupObjects = append(dupObjects, documents.StagingKey(id.TenantID, v.ID))
			}
			inserted = append(inserted, v.ID)
		}
		n, err := h.versions.CountLinkUploads(ctx, id.TenantID, handoverID)
		if err != nil {
			return result, err
		}
		if n > maxLinkUploads {
			return result, errcode.New(errcode.HandoverTooLarge, "")
		}
		state := link.State
		if state == lifecycle.LinkNeedsDownload && len(drafts) > 0 {
			moved, err := h.store.MoveLink(ctx, id.TenantID, handoverID, linkNo, lifecycle.LinkUploaded, id.UserID)
			if err != nil {
				return result, err
			}
			state = moved.State
		}
		if len(inserted) == 0 {
			return result, nil
		}
		if err := h.linkMarked(ctx, id, locked, linkNo, state, inserted); err != nil {
			return result, err
		}
		if tender != nil && h.docs.hooks != nil {
			return result, h.docs.hooks.CheckRequiredDocuments(ctx, id, tender.ID, required)
		}
		return result, nil
	})
	if err != nil {
		return LinkRecording{}, false, err
	}
	if stored.TenderID != nil && !replayed {
		h.docs.settle(ctx, id.TenantID, *stored.TenderID, filed, dupObjects)
	}
	out, err := h.linkRecorded(ctx, id, handoverID, linkNo, items)
	return out, replayed, err
}

// linkDrafts checks each staged file as an upload is checked and drafts its version (LLD §7.2.23 step 5).
func (h *Handovers) linkDrafts(ctx context.Context, id identity.Identity, stored lifecycle.Handover, linkNo int,
	items []documents.Recording,
) ([]documents.Version, error) {
	prof, err := h.docs.profiles.Latest(ctx, id.TenantID)
	if err != nil {
		return nil, err
	}
	drafts := make([]documents.Version, len(items))
	for i, it := range items {
		if err := h.docs.checkSize(it.Upload.SizeBytes, it.Archive); err != nil {
			return nil, err
		}
		if err := h.docs.checkStaged(ctx, id.TenantID, it); err != nil {
			return nil, err
		}
		role, conf := claimRole(prof, it.Upload.Name, it.Upload.MediaType)
		source := documents.RoleClaim
		if it.Role != nil {
			if !prof.HasRole(*it.Role) {
				return nil, errcode.New(errcode.RoleNotInTaxonomy, "")
			}
			role, source, conf = *it.Role, documents.RolePerson, 1
		}
		name, no, by := it.Upload.Name, linkNo, id.UserID
		drafts[i] = documents.Version{
			ID: it.UploadID, TenantID: id.TenantID, HandoverID: &stored.ID, TenderID: stored.TenderID, ContentHash: it.Upload.SHA256,
			SizeBytes: it.Upload.SizeBytes, MediaType: it.Upload.MediaType, Name: &name, Role: role, RoleSource: source,
			RoleConfidence: conf, Source: documents.SourceMailLink, MailLinkNo: &no, UploadedBy: &by, DocumentID: h.docs.newID(), VersionNo: 1,
			ObjectKey: documents.HandoverObjectKey(id.TenantID, stored.ID, it.UploadID),
		}
		if stored.TenderID != nil {
			drafts[i].ObjectKey = documents.ObjectKey(id.TenantID, *stored.TenderID, it.UploadID)
		}
		if it.Archive {
			pending := "pending"
			drafts[i].ArchiveExpansion = &pending
		}
	}
	return drafts, nil
}

// alreadyRecorded is true for a repeated upload id of this handover and link, and refuses an id recorded for anything
// else (LLD §7.2.23 step 6).
func (h *Handovers) alreadyRecorded(ctx context.Context, v documents.Version) (bool, error) {
	stored, err := h.docs.store.Get(ctx, v.TenantID, v.ID)
	if errors.Is(err, documents.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	same := stored.HandoverID != nil && *stored.HandoverID == *v.HandoverID && stored.MailLinkNo != nil &&
		*stored.MailLinkNo == *v.MailLinkNo && stored.ContentHash == v.ContentHash
	if !same {
		return false, errcode.New(errcode.UploadNotFound, "")
	}
	return true, nil
}

// linkRecorded reads what a recording, or its replay, answers. The stored answer stands after the Tender closed or the
// handover was rejected, and needs view level only, as the replay of a document recording does.
func (h *Handovers) linkRecorded(ctx context.Context, id identity.Identity, handoverID uuid.UUID, linkNo int,
	items []documents.Recording,
) (LinkRecording, error) {
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return LinkRecording{}, err
	}
	stored, err := h.read(ctx, id.TenantID, handoverID)
	if err != nil {
		return LinkRecording{}, err
	}
	if stored.TenderID != nil {
		_, err := h.docs.tenders.Load(ctx, id, *stored.TenderID, access.LevelView, false)
		if e, ok := errcode.As(err); ok && e.Code == errcode.TenderNotFound {
			return LinkRecording{}, errcode.New(errcode.HandoverNotFound, "")
		}
		if err != nil {
			return LinkRecording{}, err
		}
	}
	link, err := h.link(ctx, id.TenantID, handoverID, linkNo)
	if err != nil {
		return LinkRecording{}, err
	}
	var out LinkRecording
	if out.Versions, err = h.docs.stored(ctx, id.TenantID, items); err != nil {
		return out, err
	}
	out.Link, err = h.linkView(ctx, stored, link)
	return out, err
}

// MarkLink marks a link as not needed, or undoes the mark (LLD §7.2.23 step 9).
func (h *Handovers) MarkLink(ctx context.Context, id identity.Identity, handoverID uuid.UUID, linkNo int, to lifecycle.LinkState) (LinkView, error) {
	if to != lifecycle.LinkNotNeeded && to != lifecycle.LinkNeedsDownload {
		return LinkView{}, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "state", Message: "is not_needed or needs_download"})
	}
	stored, _, err := h.linkTarget(ctx, id, handoverID, linkNo)
	if err != nil {
		return LinkView{}, err
	}
	var out lifecycle.FileLink
	_, err = h.docs.local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		locked, _, link, err := h.lockLink(ctx, id.TenantID, handoverID, linkNo, nil)
		if err != nil {
			return idempotency.Result{}, err
		}
		if out = link; link.State == to {
			return idempotency.Result{}, nil
		}
		if link.State != lifecycle.LinkNeedsDownload && link.State != lifecycle.LinkNotNeeded {
			return idempotency.Result{}, errcode.New(errcode.HandoverLinkStateInvalid, "")
		}
		if out, err = h.store.MoveLink(ctx, id.TenantID, handoverID, linkNo, to, id.UserID); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{}, h.linkMarked(ctx, id, locked, linkNo, to, nil)
	})
	if err != nil {
		return LinkView{}, err
	}
	return h.linkView(ctx, stored, out)
}
