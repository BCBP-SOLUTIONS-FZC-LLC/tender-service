package documents

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultDeleted  = "document_version_deleted"
	resultRestored = "document_version_restored"
	resultMoved    = "document_version_moved"
	resultPurged   = "document_version_purged"
)

// Versions deletes, restores, moves and purges document versions (§7.2.5 to §7.2.8).
type Versions struct {
	hooks      portdoc.AuthoringHooks
	tenders    portlc.TenderAccess
	store      portdoc.Store
	writer     portdoc.VersionWriter
	objects    port.ObjectStore
	evidence   port.EvidenceLog
	outbox     port.Outbox
	writes     *write.Runner
	lease      time.Duration
	now        func() time.Time
	crypto     port.Encrypter
	keys       port.KeyService
	extraction portlc.ExtractionTrigger
	log        port.Logger
	metrics    port.Metrics
}

func NewVersions(tenders portlc.TenderAccess, store portdoc.Store, writer portdoc.VersionWriter, objects port.ObjectStore,
	log port.EvidenceLog, out port.Outbox, writes *write.Runner, crypto port.Encrypter, lease time.Duration,
) *Versions {
	return &Versions{tenders: tenders, store: store, writer: writer, objects: objects, evidence: log, outbox: out, writes: writes,
		crypto: crypto, lease: lease, now: time.Now, metrics: port.NopMetrics{}}
}

// WithMetrics names the metrics that count a move's copy that could not be deleted.
func (s *Versions) WithMetrics(m port.Metrics) *Versions {
	s.metrics = m
	return s
}

// WithLogger names the log that records a version whose object is gone.
func (s *Versions) WithLogger(l port.Logger) *Versions {
	s.log = l
	return s
}

// WithKeys names the key service that wraps the data key of a moved encrypted version for its new row.
func (s *Versions) WithKeys(k port.KeyService) *Versions {
	s.keys = k
	return s
}

func (s *Versions) newID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// Removal causes of the citation notice (§6.2.3.17).
const (
	removedDeleted = "deleted"
	removedMoved   = "moved"
)

// afterRemoval sends the citation notice of a removed version and re-runs the required-document check without it, in
// the removing transaction (§7.2.5 step 6, §7.2.7 step 9).
func (s *Versions) afterRemoval(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID, cause string, notice portdoc.SourceRecipients,
	required profile.RequiredDocumentsInput,
) error {
	if s.hooks == nil {
		return nil
	}
	if err := s.hooks.SourceRemoved(ctx, id, tenderID, versionID, cause, notice); err != nil {
		return err
	}
	return s.hooks.CheckRequiredDocuments(ctx, id, tenderID, required)
}

// removalNotice reads the recipients of the citation notice with the peer calls it needs, before the removing
// transaction opens.
func (s *Versions) removalNotice(ctx context.Context, id identity.Identity, t lifecycle.Tender, versionID uuid.UUID) (portdoc.SourceRecipients, error) {
	if s.hooks == nil {
		return nil, nil
	}
	return s.hooks.RemovalNotice(ctx, id, t.ID, t.Restricted, versionID)
}

// WithAuthoring names the Authoring module's hooks of the version writes.
func (s *Versions) WithAuthoring(h portdoc.AuthoringHooks) *Versions {
	s.hooks = h
	return s
}

// authorize requires a Tender Admin with edit level on the Tender (§7.2.5 step 1).
func (s *Versions) authorize(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return lifecycle.Tender{}, errcode.New(errcode.RoleInsufficient, "")
	}
	return s.tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
}

// lockVersion locks the Tender, then the version (§7.2.5 step 2).
func (s *Versions) lockVersion(ctx context.Context, tenantID, tenderID, documentID, versionID uuid.UUID) (lifecycle.Tender, documents.Version, error) {
	t, err := s.tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return t, documents.Version{}, err
	}
	v, err := s.writer.GetForUpdate(ctx, tenantID, versionID)
	return t, v, belongs(v, err, tenderID, documentID)
}

func belongs(v documents.Version, err error, tenderID, documentID uuid.UUID) error {
	if errors.Is(err, documents.ErrNotFound) || (err == nil && (v.TenderID == nil || *v.TenderID != tenderID || v.DocumentID != documentID)) {
		return errcode.New(errcode.DocumentVersionNotFound, "")
	}
	return err
}

func (s *Versions) append(ctx context.Context, id identity.Identity, chain uuid.UUID, entry string, facts map[string]any) error {
	return s.appendText(ctx, id, s.newID(), chain, entry, facts, nil)
}

// appendText writes an entry whose free text, the person's reason, sits in the entry-text row (§7.1.0).
func (s *Versions) appendText(ctx context.Context, id identity.Identity, entryID, chain uuid.UUID, entry string, facts map[string]any,
	text *evidence.Text,
) error {
	if text != nil {
		facts["text_sha256"] = text.SHA256
	}
	_, err := s.evidence.Append(ctx, evidence.Draft{
		ID: entryID, TenantID: id.TenantID, ChainKey: chain, OccurredAt: s.now(), EntryType: entry,
		Actor: person(id), Payload: facts, TraceID: id.RequestID, Text: text,
	})
	return err
}

func (s *Versions) reasonText(ctx context.Context, id identity.Identity, entryID uuid.UUID, reason string) (*evidence.Text, error) {
	if reason == "" {
		return nil, nil
	}
	return write.EntryText(ctx, s.crypto, id, entryID, map[string]string{"reason": reason})
}

func (s *Versions) WithExtractions(x portlc.ExtractionTrigger) *Versions {
	s.extraction = x
	return s
}

// extractionAllowed is read before the transaction of a delete or move (§7.2.18 step 3).
func (s *Versions) extractionAllowed(ctx context.Context, tenantID uuid.UUID) bool {
	return s.extraction != nil && s.extraction.Allowed(ctx, tenantID)
}

// askExtraction asks for a coalesced extraction of a live Tender in the transaction (§7.2.5 step 6, §7.2.7 step 9).
func (s *Versions) askExtraction(ctx context.Context, allowed bool, t lifecycle.Tender) error {
	if !allowed || t.State.Closed() {
		return nil
	}
	return s.extraction.Ask(ctx, t.TenantID, t.ID)
}

func (s *Versions) read(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	return s.store.Get(ctx, tenantID, versionID)
}

// Delete soft-deletes a version with reason person (§7.2.5).
func (s *Versions) Delete(ctx context.Context, id identity.Identity, key *write.Key, tenderID, documentID, versionID uuid.UUID, reason string) (documents.Version, bool, error) {
	tender, err := s.authorize(ctx, id, tenderID)
	if err != nil {
		return documents.Version{}, false, err
	}
	if res, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return documents.Version{}, false, err
		}
		out, err := s.read(ctx, id.TenantID, res.ID)
		return out, true, err
	}
	entryID := s.newID()
	text, err := s.reasonText(ctx, id, entryID, reason)
	if err != nil {
		return documents.Version{}, false, err
	}
	extract := s.extractionAllowed(ctx, id.TenantID)
	notice, err := s.removalNotice(ctx, id, tender, versionID)
	if err != nil {
		return documents.Version{}, false, err
	}
	required, err := prepareRequired(ctx, s.hooks, id.TenantID, tender.Regime)
	if err != nil {
		return documents.Version{}, false, err
	}
	res, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		t, v, err := s.lockVersion(ctx, id.TenantID, tenderID, documentID, versionID)
		switch {
		case err != nil:
			return idempotency.Result{}, err
		case v.PurgedAt != nil:
			return idempotency.Result{}, errcode.New(errcode.DocumentPurged, "")
		case v.DeletedAt != nil:
			return idempotency.Result{}, errcode.New(errcode.DocumentAlreadyDeleted, "")
		case t.State.Closed():
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		days, err := s.writer.RetentionDays(ctx, id.TenantID)
		if err != nil {
			return idempotency.Result{}, err
		}
		deleted, err := s.writer.SoftDelete(ctx, id.TenantID, versionID, documents.ReasonPerson, s.now().AddDate(0, 0, days))
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.appendText(ctx, id, entryID, tenderID, documents.EntryDeleted, documents.DeletedFacts(deleted), text); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.outbox.Enqueue(ctx, deletedEvent(t, deleted)); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.askExtraction(ctx, extract, t); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.afterRemoval(ctx, id, tenderID, versionID, removedDeleted, notice, required); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultDeleted, ID: versionID}, nil
	})
	if err != nil {
		return documents.Version{}, false, err
	}
	v, err := s.read(ctx, id.TenantID, res.ID)
	return v, replayed, err
}

func deletedEvent(t lifecycle.Tender, v documents.Version) port.Event {
	return port.Event{Type: documents.EventDocumentDeleted, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: documents.DeletedEvent(v)}
}

// Restore restores a version a person deleted, before its purge time (§7.2.6).
func (s *Versions) Restore(ctx context.Context, id identity.Identity, key *write.Key, tenderID, documentID, versionID uuid.UUID) (documents.Version, bool, error) {
	tender, err := s.authorize(ctx, id, tenderID)
	if err != nil {
		return documents.Version{}, false, err
	}
	required, err := prepareRequired(ctx, s.hooks, id.TenantID, tender.Regime)
	if err != nil {
		return documents.Version{}, false, err
	}
	res, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		t, v, err := s.lockVersion(ctx, id.TenantID, tenderID, documentID, versionID)
		switch {
		case err != nil:
			return idempotency.Result{}, err
		case v.PurgedAt != nil:
			return idempotency.Result{}, errcode.New(errcode.DocumentPurged, "")
		case v.DeletedAt == nil:
			return idempotency.Result{}, errcode.New(errcode.DocumentNotDeleted, "")
		case documents.RestoreRefused(v, s.now()):
			return idempotency.Result{}, errcode.New(errcode.RestoreRefused, "")
		case t.State.Closed():
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		var duplicateOf *uuid.UUID
		switch orig, err := s.store.LiveOriginal(ctx, id.TenantID, tenderID, v.ContentHash); {
		case err == nil:
			duplicateOf = &orig.ID
		case !errors.Is(err, documents.ErrNotFound):
			return idempotency.Result{}, err
		}
		announce := v.AnnouncedAt == nil && v.TenderID != nil && v.Encrypted() && v.ArchiveExpansion == nil && v.IngestState == documents.IngestReceived
		restored, err := s.writer.Restore(ctx, id.TenantID, versionID, duplicateOf, announce)
		if errors.Is(err, documents.ErrNotFound) {
			return idempotency.Result{}, errcode.New(errcode.RestoreRefused, "")
		}
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.append(ctx, id, tenderID, documents.EntryRestored, documents.RestoredFacts(restored)); err != nil {
			return idempotency.Result{}, err
		}
		// A version the scan blocked returns to the list only: nothing downstream may take it (§7.2.22 step 11).
		var events []port.Event
		if !restored.ScanState.Blocked() {
			events = append(events, port.Event{Type: documents.EventDocumentRestored, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: documents.RestoredEvent(restored)})
		}
		if announce {
			// The encryption job finished the version while it was deleted and skipped its announcement (§7.2.19 step 6).
			events = append(events, port.Event{
				Type: documents.EventDocumentVersionReceived, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(),
				Payload: documents.ReceivedEvent(restored, t.Restricted),
			})
		}
		if len(events) > 0 {
			if err := s.outbox.Enqueue(ctx, events...); err != nil {
				return idempotency.Result{}, err
			}
		}
		if s.hooks != nil {
			if err := s.hooks.CheckRequiredDocuments(ctx, id, tenderID, required); err != nil {
				return idempotency.Result{}, err
			}
		}
		return idempotency.Result{Status: 200, Type: resultRestored, ID: versionID}, nil
	})
	if err != nil {
		return documents.Version{}, false, err
	}
	v, err := s.read(ctx, id.TenantID, res.ID)
	return v, replayed, err
}

// Moved is the source and the target version of a move.
type Moved struct {
	Source documents.Version
	Target documents.Version
}

// Move stores a new version in the target Tender and deletes the source with reason moved (§7.2.7).
func (s *Versions) Move(ctx context.Context, id identity.Identity, key *write.Key, tenderID, documentID, versionID, targetID uuid.UUID, reason string) (Moved, bool, error) {
	if key == nil {
		return Moved{}, false, errcode.New(errcode.IdempotencyKeyRequired, "")
	}
	if res, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Moved{}, false, err
		}
		for _, t := range []uuid.UUID{tenderID, targetID} {
			if _, err := s.tenders.Load(ctx, id, t, access.LevelView, false); err != nil {
				return Moved{}, false, err
			}
		}
		out, err := s.moved(ctx, id.TenantID, versionID, res.ID)
		return out, true, err
	}
	if targetID == tenderID {
		return Moved{}, false, errcode.New(errcode.MoveTargetInvalid, "")
	}
	src, err := s.authorize(ctx, id, tenderID)
	if err != nil {
		return Moved{}, false, err
	}
	if src.State.Closed() {
		return Moved{}, false, errcode.New(errcode.TenderClosed, "")
	}
	tgt, err := s.authorize(ctx, id, targetID)
	if err != nil {
		return Moved{}, false, err
	}
	if tgt.State.Closed() {
		return Moved{}, false, errcode.New(errcode.MoveTargetInvalid, "")
	}
	// The new ids follow from the key, so a repeated call after a lease takeover copies to the same object key.
	newID := uuid.NewSHA1(versionID, []byte(key.Value+targetID.String()))
	newDocID := uuid.NewSHA1(newID, []byte("document"))
	entryID := s.newID()
	text, err := s.reasonText(ctx, id, entryID, reason)
	if err != nil {
		return Moved{}, false, err
	}
	extract := s.extractionAllowed(ctx, id.TenantID)
	var draft documents.Version
	var notice portdoc.SourceRecipients
	var srcRequired, tgtRequired profile.RequiredDocumentsInput
	var res idempotency.Result
	var replayed, copied bool
	// A recording of the same bytes in the target that commits after the copy makes the effect lose the live original.
	// The key is released then, and the second run builds the move as a duplicate of that original with no copy.
	err = rerunOnOriginal(func() (err error) {
		copied = false
		res, replayed, err = s.writes.Remote(ctx, id.TenantID, key, write.Remote{
			Lease: s.lease,
			Call: func(ctx context.Context, _ bool) error {
				var err error
				if draft, copied, err = s.copyToTarget(ctx, id.TenantID, tenderID, documentID, versionID, targetID, newID, newDocID); err != nil {
					return err
				}
				if notice, err = s.removalNotice(ctx, id, src, versionID); err != nil {
					return err
				}
				if srcRequired, err = prepareRequired(ctx, s.hooks, id.TenantID, src.Regime); err != nil {
					return err
				}
				tgtRequired, err = prepareRequired(ctx, s.hooks, id.TenantID, tgt.Regime)
				return err
			},
			Effect: func(ctx context.Context) (idempotency.Result, error) {
				return s.applyMove(ctx, id, tenderID, documentID, versionID, targetID, draft, entryID, text, extract, notice, srcRequired, tgtRequired)
			},
			Release: func(err error) bool { return errors.Is(err, documents.ErrOriginalExists) },
		})
		if err != nil && copied {
			s.dropCopy(ctx, id.TenantID, draft)
		}
		return err
	})
	if err != nil {
		return Moved{}, false, err
	}
	out, err := s.moved(ctx, id.TenantID, versionID, res.ID)
	return out, replayed, err
}

func (s *Versions) moved(ctx context.Context, tenantID, sourceID, targetID uuid.UUID) (Moved, error) {
	var out Moved
	var err error
	if out.Source, err = s.read(ctx, tenantID, sourceID); err != nil {
		return out, err
	}
	out.Target, err = s.read(ctx, tenantID, targetID)
	return out, err
}

// copyToTarget reads the live source and, unless the target holds a live original of the same bytes, copies its
// object into the target Tender with its data key wrapped for the new row (§7.2.7 step 3). It returns the new version,
// not yet inserted, and whether this call put a new object in the bucket.
func (s *Versions) copyToTarget(ctx context.Context, tenantID, tenderID, documentID, versionID, targetID, newID, newDocID uuid.UUID) (documents.Version, bool, error) {
	v, err := s.store.Get(ctx, tenantID, versionID)
	if err = belongs(v, err, tenderID, documentID); err != nil {
		return v, false, err
	}
	switch {
	case v.PurgedAt != nil:
		return v, false, errcode.New(errcode.DocumentPurged, "")
	case v.DeletedAt != nil:
		return v, false, errcode.New(errcode.DocumentAlreadyDeleted, "")
	case v.Readable() == documents.ScanGateBlocked:
		return v, false, errcode.New(errcode.DocumentBlocked, "")
	}
	nv := documents.Version{
		ID: newID, TenantID: tenantID, TenderID: &targetID, DocumentID: newDocID, VersionNo: 1, ObjectKey: documents.ObjectKey(tenantID, targetID, newID),
		ContentHash: v.ContentHash, SizeBytes: v.SizeBytes, MediaType: v.MediaType, Role: v.Role, RoleSource: v.RoleSource,
		RoleConfidence: v.RoleConfidence, Name: v.Name, FolderPath: v.FolderPath,
		// The handover stays with the first Tender, so a moved version keeps only how it arrived (§2.7).
		Source: v.Source, UploadedBy: v.UploadedBy,
	}
	if v.ArchiveExpansion != nil {
		pending := "pending"
		nv.ArchiveExpansion = &pending
	}
	switch orig, err := s.store.LiveOriginal(ctx, tenantID, targetID, v.ContentHash); {
	case err == nil:
		inherit(&nv, orig)
		if nv.ArchiveExpansion != nil && orig.ArchiveExpansion != nil {
			done := "done"
			nv.ArchiveExpansion = &done
		}
		return nv, false, nil
	case !errors.Is(err, documents.ErrNotFound):
		return nv, false, err
	}
	if !v.Encrypted() {
		info, err := s.objects.Copy(ctx, stagedKey(tenantID, v), deref(v.ScanObjectVersionID), documents.StagingKey(tenantID, newID))
		if !errors.Is(err, port.ErrObjectMissing) {
			// A clean file stays clean on the copy of the scanned bytes; a pending one is scanned under its new key.
			if err == nil && v.ScanState == documents.ScanClean {
				nv.ScanState, nv.ScanCompletedAt, nv.ScanEngine, nv.ScanObjectVersionID = v.ScanState, v.ScanCompletedAt, v.ScanEngine, &info.VersionID
			}
			return nv, err == nil, err
		}
		// The encryption job may have recorded the final object and deleted the staging one since the row was read.
		now, rerr := s.store.Get(ctx, tenantID, versionID)
		if rerr != nil {
			return nv, false, rerr
		}
		if !now.Encrypted() {
			return nv, false, objectGone(s.log, v, err)
		}
		v = now
	}
	wrapped, keyVersion, err := s.wrapForCopy(ctx, v, newID)
	if err != nil {
		return nv, false, err
	}
	info, err := s.objects.Copy(ctx, v.ObjectKey, *v.ObjectVersionID, nv.ObjectKey)
	if err != nil {
		return nv, false, objectGone(s.log, v, err)
	}
	nv.ObjectVersionID, nv.WrappedDataKey, nv.DataKeyVersion, nv.EncryptedAt = &info.VersionID, &wrapped, &keyVersion, v.EncryptedAt
	nv.ScanState, nv.ScanCompletedAt, nv.ScanEngine = v.ScanState, v.ScanCompletedAt, v.ScanEngine
	return nv, true, nil
}

// dropCopy deletes the object a move copied into the target Tender when the move did not commit, after its transaction
// and never inside it (LLD §7.2.7 step 3). A version row under the new id means the move committed whatever the error
// said, so the object stays. A failed delete leaves an orphan that is logged and counted, and the move answers its own
// error.
func (s *Versions) dropCopy(ctx context.Context, tenantID uuid.UUID, draft documents.Version) {
	ctx = context.WithoutCancel(ctx)
	key := documents.StagingKey(tenantID, draft.ID)
	if draft.Encrypted() {
		key = draft.ObjectKey
	}
	_, err := s.store.Get(ctx, tenantID, draft.ID)
	switch {
	case err == nil:
		return
	case errors.Is(err, documents.ErrNotFound):
		if draft.Encrypted() {
			err = s.objects.Delete(ctx, key, *draft.ObjectVersionID)
		} else {
			err = s.objects.DeleteStaged(ctx, key)
		}
		if errors.Is(err, port.ErrObjectMissing) {
			return
		}
	}
	if err == nil {
		return
	}
	s.metrics.MoveCopyDeleteFailure()
	if s.log != nil {
		s.log.Error("the object copied for a version move that did not commit was not deleted", map[string]any{
			"version_id": draft.ID.String(), "object_key": key, "error": err.Error(),
		})
	}
}

// wrapForCopy rebinds the source's data key to the copy's row id, because transit binds a wrapped key to its row and the
// request role may not rewrap (§16.16 rules 2 and 3). A duplicate's key is wrapped for its original, unless it is a
// restored one with an object of its own.
func (s *Versions) wrapForCopy(ctx context.Context, v documents.Version, newID uuid.UUID) (string, int, error) {
	return s.keys.Rebind(ctx, v.TenantID, versionTable, v.KeyRowID(), versionTable, newID, *v.WrappedDataKey)
}

func (s *Versions) applyMove(ctx context.Context, id identity.Identity, tenderID, documentID, versionID, targetID uuid.UUID,
	draft documents.Version, entryID uuid.UUID, text *evidence.Text, extract bool, notice portdoc.SourceRecipients,
	srcRequired, tgtRequired profile.RequiredDocumentsInput,
) (idempotency.Result, error) {
	ids := []uuid.UUID{tenderID, targetID}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	locked := map[uuid.UUID]lifecycle.Tender{}
	for _, tid := range ids {
		t, err := s.tenders.Lock(ctx, id.TenantID, tid)
		if err != nil {
			return idempotency.Result{}, err
		}
		locked[tid] = t
	}
	src, tgt := locked[tenderID], locked[targetID]
	v, err := s.writer.GetForUpdate(ctx, id.TenantID, versionID)
	switch err = belongs(v, err, tenderID, documentID); {
	case err != nil:
		return idempotency.Result{}, err
	case v.DeletedAt != nil:
		return idempotency.Result{}, errcode.New(errcode.DocumentAlreadyDeleted, "")
	case v.Readable() == documents.ScanGateBlocked:
		return idempotency.Result{}, errcode.New(errcode.DocumentBlocked, "")
	case src.State.Closed():
		return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
	case tgt.State.Closed():
		return idempotency.Result{}, errcode.New(errcode.MoveTargetInvalid, "")
	}
	if draft.DuplicateOfID != nil {
		// The original may have been encrypted since the copy was drafted; the target's lock now holds the job back.
		switch orig, err := s.store.LiveOriginal(ctx, id.TenantID, targetID, draft.ContentHash); {
		case err == nil:
			inherit(&draft, orig)
		case !errors.Is(err, documents.ErrNotFound):
			return idempotency.Result{}, err
		}
	}
	draft.ReceivedAt = s.now()
	announced := draft.Encrypted() && draft.ArchiveExpansion == nil
	if announced {
		at := s.now()
		draft.AnnouncedAt = &at
	}
	target, _, err := s.store.Insert(ctx, draft)
	if err != nil {
		return idempotency.Result{}, err
	}
	days, err := s.writer.RetentionDays(ctx, id.TenantID)
	if err != nil {
		return idempotency.Result{}, err
	}
	deleted, err := s.writer.SoftDelete(ctx, id.TenantID, versionID, documents.ReasonMoved, s.now().AddDate(0, 0, days))
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.appendText(ctx, id, entryID, tenderID, documents.EntryMoved, documents.MovedFacts(deleted, target), text); err != nil {
		return idempotency.Result{}, err
	}
	targetFacts := documents.MovedFacts(deleted, target)
	if text != nil {
		targetFacts["text_sha256"] = text.SHA256
	}
	if err := s.append(ctx, id, targetID, documents.EntryMoved, targetFacts); err != nil {
		return idempotency.Result{}, err
	}
	events := []port.Event{deletedEvent(src, deleted)}
	// An unencrypted target is announced by the encryption job (§7.2.19), and an archive is never announced.
	if announced {
		events = append(events, port.Event{
			Type: documents.EventDocumentVersionReceived, TenantID: tgt.TenantID, OrderingKey: tgt.ID, Subject: tgt.ID.String(),
			Payload: documents.ReceivedEvent(target, tgt.Restricted),
		})
	}
	if err := s.outbox.Enqueue(ctx, events...); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.askExtraction(ctx, extract, src); err != nil {
		return idempotency.Result{}, err
	}
	if err := s.afterRemoval(ctx, id, tenderID, versionID, removedMoved, notice, srcRequired); err != nil {
		return idempotency.Result{}, err
	}
	if s.hooks != nil {
		if err := s.hooks.CheckRequiredDocuments(ctx, id, targetID, tgtRequired); err != nil {
			return idempotency.Result{}, err
		}
	}
	return idempotency.Result{Status: 200, Type: resultMoved, ID: target.ID}, nil
}

// Purge deletes and purges at once a version that belongs to no Tender (§7.2.8).
func (s *Versions) Purge(ctx context.Context, id identity.Identity, key *write.Key, documentID, versionID uuid.UUID, reason string) (documents.Version, bool, error) {
	if !id.IsTenantAdmin() {
		return documents.Version{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	if key == nil {
		return documents.Version{}, false, errcode.New(errcode.IdempotencyKeyRequired, "")
	}
	if res, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return documents.Version{}, false, err
		}
		out, err := s.read(ctx, id.TenantID, res.ID)
		return out, true, err
	}
	v, err := s.store.Get(ctx, id.TenantID, versionID)
	if err == nil && v.DocumentID != documentID {
		err = documents.ErrNotFound
	}
	if errors.Is(err, documents.ErrNotFound) {
		return v, false, errcode.New(errcode.DocumentVersionNotFound, "")
	}
	if err != nil {
		return v, false, err
	}
	if err := purgeable(v); err != nil {
		return v, false, err
	}
	entryID := s.newID()
	text, err := s.reasonText(ctx, id, entryID, reason)
	if err != nil {
		return v, false, err
	}
	res, replayed, err := s.purge(ctx, id, key, v, entryID, text)
	if errors.Is(err, errEncryptedMeanwhile) {
		if v, err = s.store.Get(ctx, id.TenantID, versionID); err == nil {
			res, replayed, err = s.purge(ctx, id, key, v, entryID, text)
		}
	}
	if err != nil {
		return documents.Version{}, false, err
	}
	out, err := s.read(ctx, id.TenantID, res.ID)
	return out, replayed, err
}

// errEncryptedMeanwhile rolls a purge back when the encryption job recorded the final object after the purge read the row
// and deleted the staging object, so the purge starts again and deletes the final one (§7.2.19 step 7).
var errEncryptedMeanwhile = errors.New("the version was encrypted while it was purged")

// purge soft-deletes v, deletes its stored object and marks its row purged, in that order (LLD §7.2.8 steps 3 and 4):
// a stop in between leaves a deleted version, which a retry or the purge job finishes.
func (s *Versions) purge(ctx context.Context, id identity.Identity, key *write.Key, v documents.Version, entryID uuid.UUID, text *evidence.Text) (idempotency.Result, bool, error) {
	versionID := v.ID
	// Nothing here depends on an earlier attempt, so every failure frees the key and a retry runs at once.
	release := func(error) bool { return true }
	return s.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: s.lease,
		Claimed: func(ctx context.Context) error {
			var err error
			v, err = s.deleteForPurge(ctx, id, versionID)
			return err
		},
		// A version that waits for its scan stops at the soft delete: the purge job finishes it once it has a verdict
		// (§7.2.8 step 4, §7.2.22 step 12).
		Call: func(ctx context.Context, _ bool) error {
			if v.ScanState == documents.ScanPending {
				return nil
			}
			return removeObject(ctx, s.objects, s.writer.ObjectSharers, v)
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if v.ScanState == documents.ScanPending {
				return idempotency.Result{Status: 200, Type: resultPurged, ID: versionID}, nil
			}
			return s.markPurged(ctx, id, v, entryID, text)
		},
		ReleaseCall: release,
		Release:     release,
	})
}

// deleteForPurge is the first transaction of a purge. A version a job deleted already keeps that deletion and its entry.
func (s *Versions) deleteForPurge(ctx context.Context, id identity.Identity, versionID uuid.UUID) (documents.Version, error) {
	locked, err := s.writer.GetForUpdate(ctx, id.TenantID, versionID)
	if err != nil {
		return locked, err
	}
	if err := purgeable(locked); err != nil || locked.DeletedAt != nil {
		return locked, err
	}
	deleted, err := s.writer.SoftDeleteAtOnce(ctx, id.TenantID, versionID, documents.ReasonForeignPurge)
	if err != nil {
		return locked, err
	}
	return deleted, s.append(ctx, id, id.TenantID, documents.EntryDeleted, documents.DeletedFacts(deleted))
}

// markPurged is the second transaction of a purge; v is the row whose object was deleted.
func (s *Versions) markPurged(ctx context.Context, id identity.Identity, v documents.Version, entryID uuid.UUID, text *evidence.Text) (idempotency.Result, error) {
	versionID := v.ID
	locked, err := s.writer.GetForUpdate(ctx, id.TenantID, versionID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := purgeable(locked); err != nil {
		return idempotency.Result{}, err
	}
	if locked.Encrypted() && !v.Encrypted() {
		return idempotency.Result{}, errEncryptedMeanwhile
	}
	purged, err := s.writer.MarkPurged(ctx, id.TenantID, versionID)
	if err != nil {
		return idempotency.Result{}, err
	}
	if err := s.appendText(ctx, id, entryID, id.TenantID, documents.EntryPurged, documents.PurgedFacts(purged), text); err != nil {
		return idempotency.Result{}, err
	}
	// A tenant-level library_item version handed to ingestion also enqueues TenderDocumentPurged (§7.2.8 step 5).
	if purged.HandedToIngestion() {
		if err := s.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentPurged, TenantID: purged.TenantID, OrderingKey: purged.TenantID, Subject: purged.TenantID.String(),
			Payload: documents.PurgedEvent(purged),
		}); err != nil {
			return idempotency.Result{}, err
		}
	}
	return idempotency.Result{Status: 200, Type: resultPurged, ID: versionID}, nil
}

func purgeable(v documents.Version) error {
	switch {
	case v.TenderID != nil:
		return errcode.New(errcode.PurgeNotAllowed, "")
	case v.PurgedAt != nil:
		return errcode.New(errcode.DocumentPurged, "")
	case v.Cited:
		return errcode.New(errcode.PurgeNotAllowed, "")
	}
	return nil
}

type sharersFunc func(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error)

// removeObject deletes the stored object version when no other unpurged row shares it. A missing object
// counts as deleted (§7.2.8 step 3, §7.2.9 step 4). An unencrypted duplicate shares its original's staging object.
func removeObject(ctx context.Context, objects port.ObjectStore, sharers sharersFunc, v documents.Version) error {
	n, err := sharers(ctx, v.TenantID, v.ID, v.ObjectKey)
	if err != nil || n > 0 {
		return err
	}
	if v.Encrypted() {
		err = objects.Delete(ctx, v.ObjectKey, *v.ObjectVersionID)
	} else {
		err = objects.DeleteStaged(ctx, stagedKey(v.TenantID, v))
	}
	if errors.Is(err, port.ErrObjectMissing) {
		return nil
	}
	return err
}
