// Package documents holds the use cases of the Documents module (LLD §7.2).
package documents

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultVersion = "document_version"
	presignTTL    = 15 * time.Minute
	uploadLimiter = "upload_url"
)

type Config struct {
	DocumentMaxBytes int64
	ArchiveMaxBytes  int64
}

// Documents records, lists and serves the document versions of a Tender (§7.2.1 to §7.2.4).
type Documents struct {
	hooks    portdoc.AuthoringHooks
	cfg      Config
	tenders  portlc.TenderAccess
	store    portdoc.Store
	tenant   portdoc.TenantStore
	sysDepts port.SystemDepartments
	objects  port.ObjectStore
	profiles port.ProfileSource
	evidence port.EvidenceLog
	outbox   port.Outbox
	writes   *write.Runner
	keys     port.KeyService
	limiter  *ratelimit.Limiter
	limit    ratelimit.Limit
	triggers portlc.StageTriggers
	offers   portdoc.OfferArrivals
	partners portdoc.PartnerCheck
	log      port.Logger
	metrics  port.Metrics
	now      func() time.Time
	newID    func() uuid.UUID
}

func New(cfg Config, tenders portlc.TenderAccess, store portdoc.Store, objects port.ObjectStore, profiles port.ProfileSource,
	log port.EvidenceLog, out port.Outbox, writes *write.Runner,
) *Documents {
	return &Documents{cfg: cfg, tenders: tenders, store: store, objects: objects, profiles: profiles, evidence: log, outbox: out,
		writes: writes, metrics: port.NopMetrics{}, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// WithMetrics counts a document object read that fails its integrity check (§16.16 rule 5).
func (s *Documents) WithMetrics(m port.Metrics) *Documents {
	s.metrics = m
	return s
}

func (s *Documents) WithKeys(k port.KeyService) *Documents {
	s.keys = k
	return s
}

// WithLogger names the log that records a version whose object is gone (§7.2.4 step 4).
func (s *Documents) WithLogger(l port.Logger) *Documents {
	s.log = l
	return s
}

// WithStageTriggers names the stage trigger check, run after a recording commits (§7.1.34).
func (s *Documents) WithStageTriggers(t portlc.StageTriggers) *Documents {
	s.triggers = t
	return s
}

// WithOffers names the Procurement module's part of recording a vendor offer (§7.5.7).
func (s *Documents) WithOffers(o portdoc.OfferArrivals) *Documents {
	s.offers = o
	return s
}

// WithPartners names the check that a document's partner is an entry of the Tender's partner list (§7.6.11 step 8).
func (s *Documents) WithPartners(p portdoc.PartnerCheck) *Documents {
	s.partners = p
	return s
}

// checkPartners refuses an item whose partner is not an entry of the Tender's list that is not removed. It makes a peer
// call, so it runs before the recording transaction.
func (s *Documents) checkPartners(ctx context.Context, tenantID, tenderID uuid.UUID, items []documents.Recording) error {
	var bad []errcode.FieldError
	for i, it := range items {
		if it.PartnerID == nil {
			continue
		}
		ok := false
		if s.partners != nil {
			var err error
			if ok, err = s.partners.IsActivePartner(ctx, tenantID, tenderID, *it.PartnerID); err != nil {
				return err
			}
		}
		if !ok {
			bad = append(bad, errcode.FieldError{Field: fmt.Sprintf("documents[%d].partner_id", i), Message: "is not a partner of the Tender"})
		}
	}
	if len(bad) > 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
	}
	return nil
}

// WithLimiter names the upload-URL limiter and its calls per user and per tenant (§7.2.1 step 4).
func (s *Documents) WithLimiter(l *ratelimit.Limiter, lim ratelimit.Limit) *Documents {
	s.limiter, s.limit = l, lim
	return s
}

// UploadURLs mints one staging slot per file. It writes no row (§7.2.1).
func (s *Documents) UploadURLs(ctx context.Context, id identity.Identity, tenderID uuid.UUID, files []documents.Upload, archive bool) ([]documents.Slot, error) {
	if _, err := s.openTender(ctx, id, tenderID); err != nil {
		return nil, err
	}
	return s.mintSlots(ctx, id, files, archive, func(hash string) (documents.Version, error) {
		return s.store.LiveOriginal(ctx, id.TenantID, tenderID, hash)
	})
}

// mintSlots checks the batch and mints one staging slot per file; original finds the live original of a file's bytes
// in the scope of the upload (§7.2.1 steps 3 to 5, §7.2.21 step 2).
func (s *Documents) mintSlots(ctx context.Context, id identity.Identity, files []documents.Upload, archive bool,
	original func(hash string) (documents.Version, error),
) ([]documents.Slot, error) {
	if len(files) > documents.MaxBatch {
		return nil, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	for _, f := range files {
		if err := s.checkSize(f.SizeBytes, archive); err != nil {
			return nil, err
		}
	}
	if err := s.limiter.Allow(ctx, id.TenantID, id.UserID, uploadLimiter, s.limit); err != nil {
		return nil, err
	}
	return s.slots(ctx, id.TenantID, files, original)
}

// slots signs one staging PUT per file and names the live original of equal bytes.
func (s *Documents) slots(ctx context.Context, tenantID uuid.UUID, files []documents.Upload,
	original func(hash string) (documents.Version, error),
) ([]documents.Slot, error) {
	slots := make([]documents.Slot, len(files))
	for i, f := range files {
		vid := s.newID()
		put, err := s.objects.PresignPut(ctx, documents.StagingKey(tenantID, vid), b64(f.SHA256), f.SizeBytes, presignTTL)
		if err != nil {
			return nil, err
		}
		slots[i] = documents.Slot{ClientFileID: f.ClientFileID, UploadID: vid, URL: put.URL, Headers: put.Headers, ExpiresAt: s.now().Add(presignTTL)}
		if orig, err := original(f.SHA256); err == nil {
			slots[i].DuplicateOfID = &orig.ID
		} else if !errors.Is(err, documents.ErrNotFound) {
			return nil, err
		}
	}
	return slots, nil
}

// Record confirms uploaded files as versions of the Tender (§7.2.2).
func (s *Documents) Record(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, items []documents.Recording) ([]documents.Version, bool, error) {
	if _, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return nil, false, err
		}
		if _, err := s.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
			return nil, false, err
		}
		recorded, err := s.stored(ctx, id.TenantID, items)
		return recorded, true, err
	}
	tender, err := s.openTender(ctx, id, tenderID)
	if err != nil {
		return nil, false, err
	}
	if len(items) > documents.MaxBatch {
		return nil, false, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	drafts, err := s.draft(ctx, id.TenantID, tenderID, items)
	if err != nil {
		return nil, false, err
	}
	if err := s.checkPartners(ctx, id.TenantID, tenderID, items); err != nil {
		return nil, false, err
	}
	offers, err := s.prepareOffers(ctx, id, tenderID, items)
	if err != nil {
		return nil, false, err
	}
	required, err := prepareRequired(ctx, s.hooks, id.TenantID, tender.Regime)
	if err != nil {
		return nil, false, err
	}
	holders := s.tenders.Holders(ctx, tender, id.UserID)
	var recorded []documents.Version
	var dupObjects []string
	replayed, err := s.local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		recorded, dupObjects = nil, nil
		t, err := s.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if t.State.Closed() {
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		recorded, dupObjects, err = s.insertAll(ctx, person(id), id.RequestID, t, drafts, items, holders)
		if err != nil {
			return idempotency.Result{}, err
		}
		for i, out := range recorded {
			if apply, ok := offers[i]; ok {
				if err := apply(ctx, out.ReceivedAt); err != nil {
					return idempotency.Result{}, err
				}
			}
		}
		if s.hooks != nil {
			if err := s.hooks.CheckRequiredDocuments(ctx, id, tenderID, required); err != nil {
				return idempotency.Result{}, err
			}
		}
		return idempotency.Result{Status: 201, Type: resultVersion, ID: drafts[0].ID}, nil
	})
	if err != nil {
		return nil, false, err
	}
	if replayed {
		recorded, err = s.stored(ctx, id.TenantID, items)
		return recorded, true, err
	}
	s.settle(ctx, id.TenantID, tenderID, recorded, dupObjects)
	return recorded, false, nil
}

// draft checks each staged file and builds the version the recording inserts. Every source of a file runs it (§7.2.2
// steps 3 to 5).
func (s *Documents) draft(ctx context.Context, tenantID, tenderID uuid.UUID, items []documents.Recording) ([]documents.Version, error) {
	prof, err := s.profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	drafts := make([]documents.Version, len(items))
	for i, it := range items {
		if err := s.checkSize(it.Upload.SizeBytes, it.Archive); err != nil {
			return nil, err
		}
		if err := s.checkStaged(ctx, tenantID, it); err != nil {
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
		name := it.Upload.Name
		drafts[i] = documents.Version{
			ID: it.UploadID, TenantID: tenantID, TenderID: &tenderID, ObjectKey: documents.ObjectKey(tenantID, tenderID, it.UploadID),
			ContentHash: it.Upload.SHA256, SizeBytes: it.Upload.SizeBytes, MediaType: it.Upload.MediaType, Role: role, RoleSource: source,
			RoleConfidence: conf, Name: &name, DocumentID: s.newID(), VersionNo: 1,
		}
		if it.Archive {
			pending := "pending"
			drafts[i].ArchiveExpansion = &pending
		}
		drafts[i].PackageID, drafts[i].VendorID, drafts[i].PartnerID = it.PackageID, it.VendorID, it.PartnerID
	}
	return drafts, nil
}

// insertAll writes the drafts in the caller's transaction, after its Tender row lock, with evidence and events under the
// actor. It answers the recorded versions and the staging keys of those that duplicate a live original (§7.2.2 steps 6, 7
// and 10).
func (s *Documents) insertAll(ctx context.Context, actor evidence.Actor, traceID string, t lifecycle.Tender, drafts []documents.Version,
	items []documents.Recording, holders []uuid.UUID,
) ([]documents.Version, []string, error) {
	var recorded []documents.Version
	var dupObjects []string
	for i, v := range drafts {
		out, dup, err := s.insert(ctx, actor, traceID, t, v, items[i].ReplacesDocumentID, holders)
		if err != nil {
			return nil, nil, err
		}
		recorded = append(recorded, out)
		if dup {
			dupObjects = append(dupObjects, documents.StagingKey(t.TenantID, v.ID))
		}
	}
	return recorded, dupObjects, nil
}

// settle runs after the recording commits: it deletes the staging objects of the duplicates and runs the Stage trigger
// check of each role (§7.2.2 step 6, §7.1.34).
func (s *Documents) settle(ctx context.Context, tenantID, tenderID uuid.UUID, recorded []documents.Version, dupObjects []string) {
	for _, k := range dupObjects {
		_ = s.objects.DeleteStaged(ctx, k)
	}
	if s.triggers == nil {
		return
	}
	for _, v := range recorded {
		s.triggers.DocumentRole(ctx, tenantID, tenderID, v.ID, v.Role)
	}
}

func (s *Documents) prepareOffers(ctx context.Context, id identity.Identity, tenderID uuid.UUID, items []documents.Recording) (
	map[int]portdoc.OfferApply, error,
) {
	applies := map[int]portdoc.OfferApply{}
	for i, it := range items {
		if it.PackageID == nil || it.VendorID == nil || s.offers == nil {
			continue
		}
		apply, err := s.offers.PrepareOffer(ctx, id, tenderID, *it.PackageID, *it.VendorID)
		if err != nil {
			return nil, err
		}
		applies[i] = apply
	}
	return applies, nil
}

// local runs the recording transaction, again once when a concurrent recording of the same bytes took the live
// original, so that the second version becomes a duplicate of the first (§7.2.2 step 6).
func (s *Documents) local(ctx context.Context, tenantID uuid.UUID, key *write.Key, fn func(context.Context) (idempotency.Result, error)) (bool, error) {
	var replayed bool
	err := rerunOnOriginal(func() (err error) {
		_, replayed, err = s.writes.Local(ctx, tenantID, key, fn)
		return err
	})
	return replayed, err
}

// rerunOnOriginal runs a recording transaction again once when it lost the live original to a concurrent recording.
func rerunOnOriginal(run func() error) error {
	err := run()
	if errors.Is(err, documents.ErrOriginalExists) {
		return run()
	}
	return err
}

// stored reads the versions a recording made; an upload id is its version's id.
func (s *Documents) stored(ctx context.Context, tenantID uuid.UUID, items []documents.Recording) ([]documents.Version, error) {
	out := make([]documents.Version, 0, len(items))
	for _, it := range items {
		v, err := s.store.Get(ctx, tenantID, it.UploadID)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// claimRole is the role the profile's file name and format rules give, or unknown (§7.2.2 step 4).
func claimRole(prof profile.Profile, name, mediaType string) (string, float64) {
	if r, ok := prof.RoleFor(name, mediaType); ok {
		return r, 0.5
	}
	return documents.RoleUnknown, 0
}

// WithAuthoring names the Authoring module's required-document check, run when versions are recorded (§7.2.20).
func (s *Documents) WithAuthoring(h portdoc.AuthoringHooks) *Documents {
	s.hooks = h
	return s
}

func person(id identity.Identity) evidence.Actor {
	return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
}

// insert writes one version in the recording transaction (§7.2.2 steps 5 to 11).
func (s *Documents) insert(ctx context.Context, actor evidence.Actor, traceID string, t lifecycle.Tender, v documents.Version,
	replaces *uuid.UUID, holders []uuid.UUID,
) (documents.Version, bool, error) {
	v.ReceivedAt = s.now()
	if replaces != nil {
		next, exists, err := s.store.NextVersionNo(ctx, t.TenantID, t.ID, *replaces)
		if err != nil {
			return v, false, err
		}
		if !exists {
			return v, false, errcode.New(errcode.ReplacedDocumentNotFound, "")
		}
		v.DocumentID, v.VersionNo = *replaces, next
	}
	orig, err := s.store.LiveOriginal(ctx, t.TenantID, t.ID, v.ContentHash)
	if err == nil && orig.ID == v.ID {
		// The upload id is already recorded: the insert below finds it and returns the version it made.
		err = documents.ErrNotFound
	}
	dup := err == nil
	switch {
	case dup:
		inherit(&v, orig)
		if v.WrappedDataKey != nil && v.ArchiveExpansion == nil {
			at := s.now()
			v.AnnouncedAt = &at
		}
		if v.ArchiveExpansion != nil && orig.ArchiveExpansion != nil {
			// An archive original's expansion records the files; the job claims only pending archives. A plain original
			// has recorded none, so its duplicate stays pending and is expanded.
			done := "done"
			v.ArchiveExpansion = &done
		}
	case !errors.Is(err, documents.ErrNotFound):
		return v, false, err
	}
	out, inserted, err := s.store.Insert(ctx, v)
	if err != nil {
		return out, false, err
	}
	if !inserted {
		// A repeated upload id of this Tender returns the version it made; another Tender's version stays hidden.
		out, err = s.store.Get(ctx, t.TenantID, v.ID)
		if err == nil && (out.TenderID == nil || *out.TenderID != t.ID || out.ContentHash != v.ContentHash) {
			return documents.Version{}, false, errcode.New(errcode.UploadNotFound, "")
		}
		return out, false, err
	}
	entry := documents.EntryReceived
	facts := receivedFacts(out)
	if dup {
		entry = documents.EntryDuplicate
		facts["duplicate_of_id"] = orig.ID
	}
	if _, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: t.TenantID, ChainKey: t.ID, OccurredAt: s.now(), EntryType: entry,
		Actor: actor, Payload: facts, TraceID: traceID,
	}); err != nil {
		return out, false, err
	}
	var events []port.Event
	if dup && out.Encrypted() && out.ArchiveExpansion == nil {
		events = append(events, s.receivedEvent(t, out))
	}
	if t.State != lifecycle.StateReceived && (replaces != nil || out.Role == documents.RoleAddendum) {
		ev, err := s.addendumEvent(ctx, t, out, replaces != nil, holders)
		if err != nil {
			return out, false, err
		}
		events = append(events, ev)
	}
	if len(events) > 0 {
		if err := s.outbox.Enqueue(ctx, events...); err != nil {
			return out, false, err
		}
	}
	return out, dup, nil
}

// inherit gives a duplicate its original's object, the four encryption values and the scan state of the object they
// share (§7.2.19 step 5, §7.2.22 step 12). The caller holds the original's row lock.
func inherit(v *documents.Version, orig documents.Version) {
	v.DuplicateOfID, v.ObjectKey, v.ObjectVersionID = &orig.ID, orig.ObjectKey, orig.ObjectVersionID
	v.WrappedDataKey, v.DataKeyVersion, v.EncryptedAt = orig.WrappedDataKey, orig.DataKeyVersion, orig.EncryptedAt
	v.ScanState, v.ScanCompletedAt, v.ScanObjectVersionID, v.ScanEngine = orig.ScanState, orig.ScanCompletedAt, orig.ScanObjectVersionID, orig.ScanEngine
}

func (s *Documents) receivedEvent(t lifecycle.Tender, v documents.Version) port.Event {
	return port.Event{
		Type: documents.EventDocumentVersionReceived, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(),
		Payload: documents.ReceivedEvent(v, t.Restricted),
	}
}

func (s *Documents) addendumEvent(ctx context.Context, t lifecycle.Tender, v documents.Version, replacement bool, holders []uuid.UUID) (port.Event, error) {
	working, err := s.tenders.WorkingDepartments(ctx, t.TenantID, t.ID)
	if err != nil {
		return port.Event{}, err
	}
	trigger := "addendum_role"
	if replacement {
		trigger = "replacement"
	}
	if working == nil {
		working = []uuid.UUID{}
	}
	return port.Event{
		Type: documents.EventAddendumReceived, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(),
		Payload: map[string]any{
			"tender_id": t.ID, "document_id": v.DocumentID, "document_version_id": v.ID, "version_number": v.VersionNo,
			"trigger": trigger, "affected_department_ids": working, "recipients": lifecycle.Recipients(t.Restricted, working, holders),
		},
	}, nil
}

// checkStaged heads the staging object: it must exist with the declared size and SHA-256 (§7.2.2 step 3).
func (s *Documents) checkStaged(ctx context.Context, tenantID uuid.UUID, it documents.Recording) error {
	info, err := s.objects.Head(ctx, documents.StagingKey(tenantID, it.UploadID))
	if errors.Is(err, port.ErrObjectMissing) {
		return errcode.New(errcode.UploadObjectMissing, "")
	}
	if err != nil {
		return err
	}
	if info.Size != it.Upload.SizeBytes || info.SHA256 != b64(it.Upload.SHA256) {
		return errcode.New(errcode.UploadHashMismatch, "")
	}
	return nil
}

func (s *Documents) checkSize(size int64, archive bool) error {
	switch {
	case archive && size > s.cfg.ArchiveMaxBytes:
		return errcode.New(errcode.ArchiveTooLarge, "")
	case !archive && size > s.cfg.DocumentMaxBytes:
		return errcode.New(errcode.UploadTooLarge, "")
	}
	return nil
}

// openTender loads a Tender for an upload: standing at edit level and a Tender that is not closed (§7.2.1).
func (s *Documents) openTender(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
	if err == nil && t.State.Closed() {
		err = errcode.New(errcode.TenderClosed, "")
	}
	return t, err
}

// prepareRequired reads the Domain Profile and seals the gap descriptions that a required-document check of a Tender
// with the Regime takes, before the transaction that runs the check opens (§7.2.20 step 2).
func prepareRequired(ctx context.Context, h portdoc.AuthoringHooks, tenantID uuid.UUID, regime *string) (profile.RequiredDocumentsInput, error) {
	if h == nil {
		return profile.RequiredDocumentsInput{}, nil
	}
	return h.PrepareRequiredDocuments(ctx, tenantID, regime)
}

type Page struct {
	Items []documents.Version
	Next  *documents.Version
}

func (s *Documents) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portdoc.ListFilter) (Page, error) {
	if _, err := s.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return Page{}, err
	}
	want := f.Limit
	f.Limit++
	rows, err := s.store.List(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: rows}
	if len(rows) > want {
		page.Items = rows[:want]
		page.Next = &page.Items[want-1]
	}
	return page, nil
}

func (s *Documents) Versions(ctx context.Context, id identity.Identity, tenderID, documentID uuid.UUID, after *int, limit int) (Page, error) {
	if _, err := s.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return Page{}, err
	}
	rows, err := s.store.Versions(ctx, id.TenantID, tenderID, documentID, after, limit+1)
	if err != nil {
		return Page{}, err
	}
	if len(rows) == 0 {
		if after != nil {
			if rows, err = s.store.Versions(ctx, id.TenantID, tenderID, documentID, nil, 1); err != nil {
				return Page{}, err
			}
		}
		if len(rows) == 0 {
			return Page{}, errcode.New(errcode.DocumentNotFound, "")
		}
		return Page{}, nil
	}
	page := Page{Items: rows}
	if len(rows) > limit {
		page.Items = rows[:limit]
		page.Next = &page.Items[limit-1]
	}
	return page, nil
}

// Content opens a version's bytes (§7.2.4 step 4). A deleted version, and one ingestion quarantined, is read by a Tender
// Admin only. A version the scan blocked is read by nobody (§7.2.22 step 11).
func (s *Documents) Content(ctx context.Context, id identity.Identity, tenderID, documentID, versionID uuid.UUID) (documents.Version, io.ReadCloser, error) {
	if _, err := s.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return documents.Version{}, nil, err
	}
	v, err := s.store.Get(ctx, id.TenantID, versionID)
	if errors.Is(err, documents.ErrNotFound) || (err == nil && (v.TenderID == nil || *v.TenderID != tenderID || v.DocumentID != documentID)) {
		return v, nil, errcode.New(errcode.DocumentVersionNotFound, "")
	}
	switch {
	case err != nil:
		return v, nil, err
	case v.PurgedAt != nil:
		return v, nil, errcode.New(errcode.DocumentPurged, "")
	case v.DeletedAt != nil && !id.HasRole(identity.RoleTenderAdmin):
		return v, nil, errcode.New(errcode.DocumentVersionNotFound, "")
	case v.ScanState.Blocked():
		return v, nil, errcode.New(errcode.DocumentBlocked, "")
	case v.IngestState == documents.IngestQuarantined && !id.HasRole(identity.RoleTenderAdmin):
		return v, nil, errcode.New(errcode.DocumentVersionNotFound, "")
	}
	body, err := s.openVersion(ctx, id.TenantID, v)
	if err != nil {
		return v, nil, err
	}
	// Read ahead of the headers, so a check that fails at once is never a complete answer (§7.2.19).
	body, err = envelope.Primed(body)
	switch {
	case errors.Is(err, envelope.ErrTampered):
		return v, nil, errcode.Wrap(errcode.InternalError, "", err)
	case err != nil:
		return v, nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return v, body, nil
}

// openVersion opens the bytes of a clean version, decrypting them with the data key its row wraps. Nothing is served
// from the staging area: a version that is not yet scanned and encrypted answers that its scan is pending (§7.2.22).
// The last part is released only once the whole file matched the row's size and hash (§7.2.19); Close closes the key.
func (s *Documents) openVersion(ctx context.Context, tenantID uuid.UUID, v documents.Version) (io.ReadCloser, error) {
	switch v.Readable() {
	case documents.ScanGateBlocked:
		return nil, errcode.New(errcode.DocumentBlocked, "")
	case documents.ScanGatePending:
		return nil, errcode.New(errcode.DocumentScanPending, "")
	case documents.ScanGateOpen:
	}
	key, err := s.keys.UnwrapDataKey(ctx, tenantID, versionTable, v.KeyRowID(), *v.WrappedDataKey)
	if err != nil {
		return nil, err
	}
	if err := envelope.CheckKey(key); err != nil {
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	object, err := s.objects.Get(ctx, v.ObjectKey, deref(v.ObjectVersionID))
	if err != nil {
		key.Close()
		return nil, objectGone(s.log, v, err)
	}
	plain, err := envelope.NewVerifiedReader(key, v.SizeBytes, v.ContentHash, object)
	if err != nil {
		key.Close()
		_ = object.Close()
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	return &decrypted{Reader: port.TamperCounting(s.metrics, plain), plain: plain, object: object, key: key}, nil
}

// stagedKey is the staging object that holds the bytes of a version not yet encrypted: that of the row its object key
// names (LLD §7.2.19 step 10).
func stagedKey(tenantID uuid.UUID, v documents.Version) string {
	return documents.StagingKey(tenantID, v.KeyRowID())
}

// Source reads document versions for the pricing package of another module: the version's row, and its bytes opened
// after the caller has checked that the version is its own to read.
type Source struct{ docs *Documents }

func (s *Documents) Source() *Source { return &Source{docs: s} }

func (x *Source) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	return x.docs.store.Get(ctx, tenantID, versionID)
}

func (x *Source) Open(ctx context.Context, tenantID uuid.UUID, v documents.Version) (io.ReadCloser, error) {
	return x.docs.openVersion(ctx, tenantID, v)
}

// objectGone answers a version whose object is no longer in the bucket as a version that is not found, and logs it.
func objectGone(log port.Logger, v documents.Version, err error) error {
	if !errors.Is(err, port.ErrObjectMissing) {
		return err
	}
	if log != nil {
		fields := map[string]any{"document_id": v.DocumentID.String(), "version_id": v.ID.String()}
		if v.TenderID != nil {
			fields["tender_id"] = v.TenderID.String()
		}
		log.Error("document version object is missing", fields)
	}
	return errcode.New(errcode.DocumentVersionNotFound, "")
}

type decrypted struct {
	io.Reader
	plain  io.Closer
	object io.Closer
	key    *libenv.DataKey
}

func (d *decrypted) Close() error {
	_ = d.plain.Close()
	d.key.Close()
	return d.object.Close()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func receivedFacts(v documents.Version) map[string]any {
	p := map[string]any{
		"document_version_id": v.ID, "document_id": v.DocumentID, "version_no": v.VersionNo,
		"content_hash": v.ContentHash, "size_bytes": v.SizeBytes, "media_type": v.MediaType, "document_role": v.Role,
		"role_source": string(v.RoleSource), "name_sha256": evidence.HashText(nameOf(v)),
	}
	if v.TenderID != nil {
		p["tender_id"] = v.TenderID
	}
	return p
}

func nameOf(v documents.Version) string {
	if v.Name == nil {
		return ""
	}
	return *v.Name
}

// b64 turns the hex SHA-256 of the API into the base64 form S3 reports.
func b64(hexSum string) string {
	raw, _ := hex.DecodeString(hexSum)
	return base64.StdEncoding.EncodeToString(raw)
}
